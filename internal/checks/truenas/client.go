// Package truenas reads TrueNAS task state over the JSON-RPC websocket API.
package truenas

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/zekihan/argus/internal/config"
	"github.com/zekihan/argus/internal/runner"
)

const (
	apiPath      = "/api/current"
	fieldEnabled = "enabled"
	// A listing longer than maxTasks fails closed.
	maxTasks = 1000
	// At most maxSkipped notifications are read while waiting for one answer.
	maxSkipped = 1000
	maxKeyLen  = 512
)

// Date is a TrueNAS {"$date": milliseconds} timestamp; null leaves it unset.
type Date struct {
	Time time.Time
	Set  bool
}

func (d *Date) UnmarshalJSON(data []byte) error {
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		*d = Date{}
		return nil
	}
	var raw struct {
		Millis *json.Number `json:"$date"`
	}
	if err := json.Unmarshal(data, &raw); err != nil || raw.Millis == nil {
		return errors.New("invalid date")
	}
	ms, err := raw.Millis.Int64()
	if err != nil || ms <= 0 {
		return errors.New("invalid date")
	}
	*d = Date{Time: time.UnixMilli(ms).UTC(), Set: true}
	return nil
}

// Job is the last middleware job of a task.
type Job struct {
	State    string `json:"state"`
	Started  Date   `json:"time_started"`
	Finished Date   `json:"time_finished"`
}

// TaskState is the persisted state of a snapshot or replication task.
type TaskState struct {
	State    string `json:"state"`
	Datetime Date   `json:"datetime"`
}

// CloudSync is one cloud sync task, credentials never selected.
type CloudSync struct {
	ID          int64  `json:"id"`
	Description string `json:"description"`
	Path        string `json:"path"`
	Enabled     bool   `json:"enabled"`
	Locked      bool   `json:"locked"`
	Job         *Job   `json:"job"`
}

// ScrubTask is one scheduled pool scrub.
type ScrubTask struct {
	ID      int64  `json:"id"`
	Pool    string `json:"pool_name"`
	Enabled bool   `json:"enabled"`
}

// Scan is a pool's most recent scrub or resilver.
type Scan struct {
	Function string `json:"function"`
	State    string `json:"state"`
	Start    Date   `json:"start_time"`
	End      Date   `json:"end_time"`
	Errors   *int64 `json:"errors"`
}

// Pool is one imported pool and its last scan.
type Pool struct {
	Name string `json:"name"`
	Scan *Scan  `json:"scan"`
}

// SnapshotTask is one periodic snapshot task.
type SnapshotTask struct {
	ID      int64      `json:"id"`
	Dataset string     `json:"dataset"`
	Enabled bool       `json:"enabled"`
	State   *TaskState `json:"state"`
}

// Replication is one replication task.
type Replication struct {
	ID            int64      `json:"id"`
	TargetDataset string     `json:"target_dataset"`
	Enabled       bool       `json:"enabled"`
	State         *TaskState `json:"state"`
	Job           *Job       `json:"job"`
}

// Inventory is everything one collection reads.
type Inventory struct {
	CloudSyncs   []CloudSync
	ScrubTasks   []ScrubTask
	Pools        []Pool
	Snapshots    []SnapshotTask
	Replications []Replication
}

// query is one listing call; select keeps credentials and logs off the wire.
type query struct {
	method string
	fields []string
	dest   any
	count  func() int
}

// API is a read-only TrueNAS JSON-RPC client.
type API struct {
	origin     *url.URL
	host       string
	username   string
	apiKeyFile string
	tls        *tls.Config
}

// NewAPI builds a client that verifies the TrueNAS certificate with the
// configured CA, the leaf fingerprint, or both. The API key file is read on
// each collection.
func NewAPI(c config.TrueNAS) (*API, error) {
	origin, err := url.Parse(c.URL)
	if err != nil {
		return nil, errors.New("invalid TrueNAS url")
	}
	tlsConfig, err := tlsConfig(c, origin.Hostname())
	if err != nil {
		return nil, err
	}
	host := origin.Host
	if c.ServerName != "" {
		host = c.ServerName
	}
	return &API{
		origin:     origin,
		host:       host,
		username:   c.Username,
		apiKeyFile: c.APIKeyFile,
		tls:        tlsConfig,
	}, nil
}

func tlsConfig(c config.TrueNAS, hostname string) (*tls.Config, error) {
	cfg := &tls.Config{
		MinVersion:             tls.VersionTLS12,
		SessionTicketsDisabled: true,
		ServerName:             hostname,
		NextProtos:             []string{"http/1.1"},
	}
	if c.ServerName != "" {
		cfg.ServerName = c.ServerName
	}
	if c.CAFile != "" {
		pem, err := os.ReadFile(c.CAFile)
		if err != nil {
			return nil, errors.New("read TrueNAS CA file")
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, errors.New("TrueNAS CA file contains no certificates")
		}
		cfg.RootCAs = pool
	}
	if c.Fingerprint == "" {
		return cfg, nil
	}
	fingerprint, err := fingerprintBytes(c.Fingerprint)
	if err != nil {
		return nil, err
	}
	if cfg.RootCAs == nil {
		// Chain and host name verification is replaced by the pinned leaf check.
		cfg.InsecureSkipVerify = true //nolint:gosec // VerifyPeerCertificate enforces the SHA-256 fingerprint pin
	}
	cfg.VerifyPeerCertificate = pinnedVerifier(fingerprint)
	return cfg, nil
}

// pinnedVerifier verifies the leaf certificate against the fingerprint.
func pinnedVerifier(fingerprint []byte) func([][]byte, [][]*x509.Certificate) error {
	return func(raw [][]byte, verified [][]*x509.Certificate) error {
		var leaf []byte
		if len(verified) > 0 && len(verified[0]) > 0 {
			leaf = verified[0][0].Raw
		} else if len(raw) > 0 {
			leaf = raw[0]
		}
		if leaf == nil {
			return errTLS
		}
		sum := sha256.Sum256(leaf)
		var diff byte
		for i := range fingerprint {
			diff |= sum[i] ^ fingerprint[i]
		}
		if diff != 0 {
			return errTLS
		}
		cert, err := x509.ParseCertificate(leaf)
		if err != nil || time.Now().Before(cert.NotBefore) || time.Now().After(cert.NotAfter) {
			return errTLS
		}
		return nil
	}
}

func fingerprintBytes(s string) ([]byte, error) {
	s = strings.ToLower(strings.ReplaceAll(s, ":", ""))
	if len(s) != sha256.Size*2 {
		return nil, errors.New("fingerprint must be a SHA-256 digest")
	}
	return hex.DecodeString(s)
}

// errTLS is the only certificate error returned to the transport. Its text is
// fixed so a handshake failure cannot echo anything the server sent.
var errTLS = errors.New("tls")

// Inventory logs in with the API key and lists every task kind.
func (a *API) Inventory(ctx context.Context) (Inventory, error) {
	key, err := readKey(a.apiKeyFile)
	if err != nil {
		return Inventory{}, err
	}
	ws, err := dialWebSocket(ctx, a.origin, apiPath, a.host, a.tls)
	if err != nil {
		return Inventory{}, err
	}
	defer ws.close()
	rpc := &rpcClient{ws: ws}
	if err := rpc.login(ctx, a.username, key); err != nil {
		return Inventory{}, err
	}
	var inv Inventory
	queries := []query{
		{
			method: "cloudsync.query",
			fields: []string{
				"id",
				"description",
				"path",
				fieldEnabled,
				"locked",
				"job.state",
				"job.time_started",
				"job.time_finished",
			},
			dest:  &inv.CloudSyncs,
			count: func() int { return len(inv.CloudSyncs) },
		},
		{
			method: "pool.scrub.query",
			fields: []string{"id", "pool_name", "enabled"},
			dest:   &inv.ScrubTasks, count: func() int { return len(inv.ScrubTasks) },
		},
		{
			method: "pool.query",
			fields: []string{
				"name",
				"scan.function",
				"scan.state",
				"scan.start_time",
				"scan.end_time",
				"scan.errors",
				"scan.pause",
			},
			dest:  &inv.Pools,
			count: func() int { return len(inv.Pools) },
		},
		{
			method: "pool.snapshottask.query",
			fields: []string{"id", "dataset", fieldEnabled, "state.state", "state.datetime"},
			dest:   &inv.Snapshots, count: func() int { return len(inv.Snapshots) },
		},
		{
			method: "replication.query",
			fields: []string{
				"id",
				"target_dataset",
				fieldEnabled,
				"state.state",
				"state.datetime",
				"job.state",
				"job.time_started",
				"job.time_finished",
			},
			dest:  &inv.Replications,
			count: func() int { return len(inv.Replications) },
		},
	}
	for _, q := range queries {
		params := []any{[]any{}, map[string]any{"select": q.fields}}
		if err := rpc.call(ctx, q.method, params, q.dest); err != nil {
			return Inventory{}, err
		}
		if q.count() > maxTasks {
			return Inventory{}, runner.Fail("too_many")
		}
	}
	return inv, nil
}

func readKey(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", runner.Fail("api_key_unreadable")
	}
	key := strings.TrimRight(string(data), "\r\n")
	if key == "" || len(key) > maxKeyLen || strings.ContainsAny(key, " \t\r\n") {
		return "", runner.Fail("api_key_invalid")
	}
	return key, nil
}

type rpcClient struct {
	ws   *wsConn
	next int64
}

type rpcError struct {
	Code int `json:"code"`
	Data *struct {
		ErrName string `json:"errname"`
	} `json:"data"`
}

type rpcResponse struct {
	ID     json.RawMessage `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *rpcError       `json:"error"`
}

// call sends one request and decodes the answer with the same id into dest.
func (c *rpcClient) call(ctx context.Context, method string, params, dest any) error {
	c.next++
	id := c.next
	request, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": id, "method": method, "params": params,
	})
	if err != nil {
		return runner.Fail("request_failed")
	}
	if err := c.ws.writeFrame(ctx, opText, request); err != nil {
		return err
	}
	want := strconv.FormatInt(id, 10)
	for range maxSkipped {
		message, err := c.ws.readMessage(ctx)
		if err != nil {
			return err
		}
		var resp rpcResponse
		if err := json.Unmarshal(message, &resp); err != nil {
			return runner.Fail("decode")
		}
		// Notifications carry no id; answers to other ids are not ours.
		if string(bytes.TrimSpace(resp.ID)) != want {
			continue
		}
		if resp.Error != nil {
			return rpcFailure(resp.Error)
		}
		if len(resp.Result) == 0 || json.Unmarshal(resp.Result, dest) != nil {
			return runner.Fail("decode")
		}
		return nil
	}
	return runner.Fail("decode")
}

// rpcFailure maps a JSON-RPC error to a fixed code. Only the errno name is
// read; messages and tracebacks are never kept.
func rpcFailure(e *rpcError) error {
	if e.Data != nil {
		switch e.Data.ErrName {
		case "EACCES", "EPERM", "ENOTAUTHENTICATED":
			return runner.Fail("forbidden")
		}
	}
	return runner.Fail("rpc_error")
}

func (c *rpcClient) login(ctx context.Context, username, key string) error {
	var answer struct {
		ResponseType string `json:"response_type"`
	}
	params := []any{map[string]any{
		"mechanism": "API_KEY_PLAIN", "username": username, "api_key": key,
	}}
	if err := c.call(ctx, "auth.login_ex", params, &answer); err != nil {
		return err
	}
	if answer.ResponseType != "SUCCESS" {
		return runner.Fail("unauthorized")
	}
	return nil
}
