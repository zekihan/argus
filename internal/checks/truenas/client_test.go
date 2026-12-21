package truenas

import (
	"bufio"
	"context"
	"crypto/sha1" //nolint:gosec // RFC 6455 accept hash in the test server.
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zekihan/argus/internal/config"
	"github.com/zekihan/argus/internal/runner"
)

const testKey = "7-SuperSecretApiKeyValue"

// serverConn is the test server's side of one websocket.
type serverConn struct {
	t    *testing.T
	conn net.Conn
	br   *bufio.Reader
}

// readText reads one masked client text frame.
func (s *serverConn) readText() (byte, []byte, error) {
	var head [2]byte
	if _, err := io.ReadFull(s.br, head[:]); err != nil {
		return 0, nil, err
	}
	if head[1]&0x80 == 0 {
		return 0, nil, errors.New("client frame not masked")
	}
	length := uint64(head[1] & 0x7F)
	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(s.br, ext[:]); err != nil {
			return 0, nil, err
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(s.br, ext[:]); err != nil {
			return 0, nil, err
		}
		length = binary.BigEndian.Uint64(ext[:])
	}
	var mask [4]byte
	if _, err := io.ReadFull(s.br, mask[:]); err != nil {
		return 0, nil, err
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(s.br, payload); err != nil {
		return 0, nil, err
	}
	for i := range payload {
		payload[i] ^= mask[i%4]
	}
	return head[0] & 0x0F, payload, nil
}

// frame writes one unmasked server frame.
func (s *serverConn) frame(fin bool, opcode byte, payload []byte) {
	first := opcode
	if fin {
		first |= 0x80
	}
	out := []byte{first}
	switch n := len(payload); {
	case n <= 125:
		out = append(out, byte(n))
	case n <= 0xFFFF:
		out = append(out, 126)
		out = binary.BigEndian.AppendUint16(out, uint16(n))
	default:
		out = append(out, 127)
		out = binary.BigEndian.AppendUint64(out, uint64(n))
	}
	_, _ = s.conn.Write(append(out, payload...))
}

func (s *serverConn) text(v any) {
	data, err := json.Marshal(v)
	if err != nil {
		s.t.Error(err)
	}
	s.frame(true, opText, data)
}

type request struct {
	ID     int64           `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

func (s *serverConn) request() (request, error) {
	opcode, payload, err := s.readText()
	if err != nil {
		return request{}, err
	}
	if opcode != opText {
		return request{}, errors.New("not a text frame")
	}
	var r request
	return r, json.Unmarshal(payload, &r)
}

// wsServer starts a TLS websocket server and returns a config pinning its leaf.
func wsServer(t *testing.T, serve func(*serverConn)) config.TrueNAS {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != apiPath || r.Header.Get("Sec-WebSocket-Version") != "13" ||
			!strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			http.Error(w, "bad upgrade", http.StatusBadRequest)
			return
		}
		key := r.Header.Get("Sec-WebSocket-Key")
		conn, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = conn.Close() }()
		sum := sha1.Sum([]byte(key + acceptGUID)) //nolint:gosec // RFC 6455 accept hash.
		_, _ = rw.WriteString(
			"HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
				"Sec-WebSocket-Accept: " + base64.StdEncoding.EncodeToString(sum[:]) + "\r\n\r\n",
		)
		_ = rw.Flush()
		serve(&serverConn{t: t, conn: conn, br: rw.Reader})
	}))
	t.Cleanup(srv.Close)
	sum := sha256.Sum256(srv.Certificate().Raw)
	// The httptest certificate is self-signed, so it is also its own CA.
	caFile := filepath.Join(t.TempDir(), "ca.crt")
	block := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	if err := os.WriteFile(caFile, block, 0o600); err != nil {
		t.Fatal(err)
	}
	return config.TrueNAS{
		URL:         srv.URL,
		Username:    "argus",
		APIKeyFile:  keyFile(t, testKey),
		CAFile:      caFile,
		Fingerprint: hex.EncodeToString(sum[:]),
	}
}

func keyFile(t *testing.T, key string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "api_key")
	if err := os.WriteFile(path, []byte(key+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func liveResult(method string) any {
	switch method {
	case "cloudsync.query":
		return []any{
			map[string]any{
				"id":          1,
				"description": "Backblaze B2 - /mnt/fvault/syncthing",
				"path":        "/mnt/fvault/syncthing",
				"enabled":     true,
				"locked":      false,
				"job": map[string]any{
					"state":         "SUCCESS",
					"time_started":  map[string]any{"$date": 1797822001000},
					"time_finished": map[string]any{"$date": 1797822030000},
				},
			},
		}
	case "pool.scrub.query":
		return []any{map[string]any{"id": 1, "pool_name": "fvault", "enabled": true}}
	case "pool.query":
		return []any{map[string]any{"name": "fvault", "scan": map[string]any{
			"function":   "SCRUB",
			"state":      "FINISHED",
			"start_time": map[string]any{"$date": 1797865667000},
			"end_time":   map[string]any{"$date": 1797867036000},
			"errors":     0,
			"pause":      nil,
		}}}
	case "pool.snapshottask.query":
		return []any{
			map[string]any{
				"dataset": "fvault/homeassistant",
				"enabled": true,
				"id":      1,
				"state": map[string]any{
					"state": "FINISHED", "datetime": map[string]any{"$date": 1797888600000},
				},
			},
		}
	case "replication.query":
		return []any{
			map[string]any{
				"id":             1,
				"target_dataset": "vault/homeassistant",
				"enabled":        true,
				"state": map[string]any{
					"state":    "FINISHED",
					"datetime": map[string]any{"$date": 1797888632000},
				},
				"job": map[string]any{
					"state":         "SUCCESS",
					"time_started":  map[string]any{"$date": 1797888600000},
					"time_finished": map[string]any{"$date": 1797888632000},
				},
			},
		}
	}
	return nil
}

// rpcServer answers login and every listing from liveResult, recording requests.
func rpcServer(mu *sync.Mutex, seen *[]request) func(*serverConn) {
	return func(s *serverConn) {
		for {
			r, err := s.request()
			if err != nil {
				return
			}
			mu.Lock()
			*seen = append(*seen, r)
			mu.Unlock()
			if r.Method == "auth.login_ex" {
				s.text(
					map[string]any{
						"jsonrpc": "2.0",
						"id":      r.ID,
						"result":  map[string]any{"response_type": "SUCCESS"},
					},
				)
				continue
			}
			s.text(map[string]any{"jsonrpc": "2.0", "id": r.ID, "result": liveResult(r.Method)})
		}
	}
}

func TestInventoryLogsInAndSelectsFields(t *testing.T) {
	var mu sync.Mutex
	var seen []request
	cfg := wsServer(t, rpcServer(&mu, &seen))
	api, err := NewAPI(cfg)
	if err != nil {
		t.Fatal(err)
	}
	inv, err := api.Inventory(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	counts := []int{
		len(
			inv.CloudSyncs,
		),
		len(inv.ScrubTasks),
		len(inv.Pools),
		len(inv.Snapshots),
		len(inv.Replications),
	}
	if !slices.Equal(counts, []int{1, 1, 1, 1, 1}) || inv.Pools[0].Scan == nil {
		t.Fatalf("inventory = %+v", inv)
	}
	if job := inv.CloudSyncs[0].Job; job == nil || job.State != "SUCCESS" ||
		!job.Finished.Time.Equal(time.UnixMilli(1797822030000)) {
		t.Fatalf("cloud sync job = %+v", job)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 6 || seen[0].Method != "auth.login_ex" {
		t.Fatalf("requests = %+v", seen)
	}
	checkLogin(t, seen[0])
	for _, r := range seen[1:] {
		checkSelect(t, r)
	}
}

func checkLogin(t *testing.T, r request) {
	t.Helper()
	var login []map[string]string
	if err := json.Unmarshal(r.Params, &login); err != nil || len(login) != 1 {
		t.Fatalf("login params = %s", r.Params)
	}
	want := map[string]string{"mechanism": "API_KEY_PLAIN", "username": "argus", "api_key": testKey}
	for key, value := range want {
		if login[0][key] != value {
			t.Fatalf("login %s = %q", key, login[0][key])
		}
	}
}

// checkSelect requires a field selection that never names a credential or a
// whole job or state object.
func checkSelect(t *testing.T, r request) {
	t.Helper()
	var params []json.RawMessage
	if err := json.Unmarshal(r.Params, &params); err != nil || len(params) != 2 {
		t.Fatalf("%s params = %s", r.Method, r.Params)
	}
	var options struct {
		Select []string `json:"select"`
	}
	if err := json.Unmarshal(params[1], &options); err != nil || len(options.Select) == 0 {
		t.Fatalf("%s has no select: %s", r.Method, r.Params)
	}
	for _, field := range options.Select {
		if strings.Contains(field, "credential") || field == "job" || field == "state" {
			t.Fatalf("%s selects %s", r.Method, field)
		}
	}
}

func TestInventoryFailsClosed(t *testing.T) {
	big := strings.Repeat("x", maxMessage+1)
	cases := map[string]struct {
		serve func(*serverConn)
		want  string
	}{
		"login refused": {func(s *serverConn) {
			r, _ := s.request()
			s.text(
				map[string]any{
					"jsonrpc": "2.0",
					"id":      r.ID,
					"result":  map[string]any{"response_type": "AUTH_ERR"},
				},
			)
		}, "unauthorized"},
		"permission error": {func(s *serverConn) {
			r, _ := s.request()
			s.text(
				map[string]any{
					"jsonrpc": "2.0",
					"id":      r.ID,
					"result":  map[string]any{"response_type": "SUCCESS"},
				},
			)
			r, _ = s.request()
			s.text(map[string]any{"jsonrpc": "2.0", "id": r.ID, "error": map[string]any{
				"code":    -32001,
				"message": "Not authorized " + testKey,
				"data": map[string]any{
					"errname": "EACCES",
					"reason":  testKey,
					"trace":   map[string]any{"formatted": testKey},
				},
			}})
		}, "forbidden"},
		"other rpc error": {func(s *serverConn) {
			r, _ := s.request()
			s.text(
				map[string]any{
					"jsonrpc": "2.0",
					"id":      r.ID,
					"error":   map[string]any{"code": -32601, "message": "Method not found"},
				},
			)
		}, "rpc_error"},
		"binary frame": {func(s *serverConn) {
			_, _ = s.request()
			s.frame(true, opBinary, []byte("{}"))
		}, "protocol"},
		"masked server frame": {func(s *serverConn) {
			_, _ = s.request()
			_, _ = s.conn.Write([]byte{0x81, 0x82, 1, 2, 3, 4, 'x', 'y'})
		}, "protocol"},
		"oversized message": {func(s *serverConn) {
			_, _ = s.request()
			s.frame(false, opText, []byte(big[:maxMessage/2]))
			s.frame(true, opContinuation, []byte(big[maxMessage/2:]))
		}, "too_large"},
		"close": {func(s *serverConn) {
			_, _ = s.request()
			s.frame(true, opClose, nil)
		}, "closed"},
		"garbage": {func(s *serverConn) {
			_, _ = s.request()
			s.frame(true, opText, []byte("not json "+testKey))
		}, "decode"},
		"wrong result shape": {func(s *serverConn) {
			r, _ := s.request()
			s.text(
				map[string]any{
					"jsonrpc": "2.0",
					"id":      r.ID,
					"result":  map[string]any{"response_type": "SUCCESS"},
				},
			)
			r, _ = s.request()
			s.text(map[string]any{"jsonrpc": "2.0", "id": r.ID, "result": map[string]any{"id": 1}})
		}, "decode"},
		"invalid date": {func(s *serverConn) {
			r, _ := s.request()
			s.text(
				map[string]any{
					"jsonrpc": "2.0",
					"id":      r.ID,
					"result":  map[string]any{"response_type": "SUCCESS"},
				},
			)
			r, _ = s.request()
			s.text(map[string]any{"jsonrpc": "2.0", "id": r.ID, "result": []any{
				map[string]any{
					"id":   1,
					"path": "/mnt/a",
					"job":  map[string]any{"state": "SUCCESS", "time_finished": "yesterday"},
				},
			}})
		}, "decode"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			api, err := NewAPI(wsServer(t, tc.serve))
			if err != nil {
				t.Fatal(err)
			}
			_, err = api.Inventory(t.Context())
			if got := runner.Code(err); got != tc.want {
				t.Fatalf("code = %q (%v), want %q", got, err, tc.want)
			}
			if strings.Contains(err.Error(), "Secret") {
				t.Fatalf("error leaks the response: %v", err)
			}
		})
	}
}

func TestInventoryHandlesFragmentsPingsAndNotifications(t *testing.T) {
	pongs := make(chan []byte, 1)
	cfg := wsServer(t, func(s *serverConn) {
		for {
			r, err := s.request()
			if err != nil {
				return
			}
			// An unrelated event and an answer to another id come first.
			s.text(
				map[string]any{
					"jsonrpc": "2.0",
					"method":  "collection_update",
					"params":  map[string]any{"msg": "changed"},
				},
			)
			s.text(map[string]any{"jsonrpc": "2.0", "id": r.ID + 100, "result": []any{}})
			body := liveResult(r.Method)
			if r.Method == "auth.login_ex" {
				body = map[string]any{"response_type": "SUCCESS"}
				s.frame(true, opPing, []byte("hi"))
				opcode, payload, err := s.readText()
				if err != nil || opcode != opPong {
					t.Errorf("pong = %d %q %v", opcode, payload, err)
				}
				pongs <- payload
			}
			data, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": r.ID, "result": body})
			if err != nil {
				t.Errorf("marshal: %v", err)
				return
			}
			half := len(data) / 2
			s.frame(false, opText, data[:half])
			s.frame(true, opContinuation, data[half:])
		}
	})
	api, err := NewAPI(cfg)
	if err != nil {
		t.Fatal(err)
	}
	inv, err := api.Inventory(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if string(<-pongs) != "hi" || len(inv.Replications) != 1 {
		t.Fatalf("inventory = %+v", inv)
	}
}

// expectCode runs one collection against cfg and requires the failure code.
func expectCode(ctx context.Context, t *testing.T, cfg config.TrueNAS, want string) {
	t.Helper()
	api, err := NewAPI(cfg)
	if err != nil {
		t.Fatal(err)
	}
	_, err = api.Inventory(ctx)
	if got := runner.Code(err); got != want {
		t.Fatalf("code = %q (%v), want %q", got, err, want)
	}
}

// plainServer is a TLS server that is not a websocket endpoint.
func plainServer(t *testing.T, handler http.Handler) config.TrueNAS {
	t.Helper()
	srv := httptest.NewTLSServer(handler)
	t.Cleanup(srv.Close)
	sum := sha256.Sum256(srv.Certificate().Raw)
	return config.TrueNAS{
		URL:         srv.URL,
		Username:    "argus",
		APIKeyFile:  keyFile(t, testKey),
		Fingerprint: hex.EncodeToString(sum[:]),
	}
}

func TestInventoryKeyFile(t *testing.T) {
	cfg := config.TrueNAS{
		URL: "https://127.0.0.1:1", Username: "argus", APIKeyFile: "/no/such/key",
		Fingerprint: strings.Repeat("ab", 32),
	}
	expectCode(t.Context(), t, cfg, "api_key_unreadable")
	cfg.APIKeyFile = keyFile(t, "two words")
	expectCode(t.Context(), t, cfg, "api_key_invalid")
}

func TestInventoryVerifiesTheCertificate(t *testing.T) {
	cfg := wsServer(t, func(*serverConn) {})
	cfg.Fingerprint = strings.Repeat("ab", 32)
	expectCode(t.Context(), t, cfg, "tls")

	cfg = wsServer(t, func(*serverConn) {})
	cfg.Fingerprint, cfg.ServerName = "", "truenas.invalid"
	expectCode(t.Context(), t, cfg, "tls")

	var mu sync.Mutex
	var seen []request
	cfg = wsServer(t, rpcServer(&mu, &seen))
	cfg.Fingerprint, cfg.ServerName = "", "example.com"
	api, err := NewAPI(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := api.Inventory(t.Context()); err != nil {
		t.Fatal("the CA alone did not verify the server:", err)
	}
}

func TestInventoryUpgradeFailures(t *testing.T) {
	cfg := plainServer(t, http.NotFoundHandler())
	expectCode(t.Context(), t, cfg, "http")
	cfg = plainServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	expectCode(t.Context(), t, cfg, "forbidden")
}

func TestInventoryHonorsTheDeadline(t *testing.T) {
	cfg := wsServer(t, func(s *serverConn) {
		_, _ = s.request()
		// Never answer; the read ends when the client gives up.
		_, _, _ = s.readText()
	})
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	expectCode(ctx, t, cfg, "timeout")
}
