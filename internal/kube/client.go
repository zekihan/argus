// Package kube is a small hand-written Kubernetes API client: paginated
// lists, single-object GET, ConfigMap get/update and nothing else.
package kube

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

// Error codes. They are the only diagnostics a Kubernetes failure produces.
const (
	CodeForbidden    = "forbidden"
	CodeUnauthorized = "unauthorized"
	CodeNotFound     = "not_found"
	CodeConflict     = "conflict"
	CodeHTTP         = "api_error"
	CodeUnreachable  = "unreachable"
	CodeTimeout      = "timeout"
	CodeInvalid      = "invalid_response"
	CodeBudget       = "over_budget"
	CodeToken        = "token_unavailable" //nolint:gosec // Response reason code, not a credential.
	CodeClient       = "client_error"
)

// Error contains only client-generated diagnostics, never response bodies or credentials.
type Error struct {
	Code   string
	Status int
	Path   string
}

func (e *Error) Error() string {
	if e.Status != 0 {
		return fmt.Sprintf("kubernetes %s (HTTP %d) for %s", e.Code, e.Status, e.Path)
	}
	return fmt.Sprintf("kubernetes %s for %s", e.Code, e.Path)
}

// CodeOf maps any error to a fixed code without exposing its text.
func CodeOf(err error) string {
	var kerr *Error
	switch {
	case err == nil:
		return ""
	case errors.As(err, &kerr):
		return kerr.Code
	case errors.Is(err, context.DeadlineExceeded):
		return CodeTimeout
	default:
		return CodeClient
	}
}

// IsConflict reports a failed precondition (HTTP 409).
func IsConflict(err error) bool { return CodeOf(err) == CodeConflict }

// IsNotFound reports HTTP 404.
func IsNotFound(err error) bool { return CodeOf(err) == CodeNotFound }

type Client struct {
	BaseURL   string
	TokenFile string
	HTTP      *http.Client
	UserAgent string

	mu     sync.Mutex
	health Health
	// Paths holds the latest permission outcome per resource path.
	paths map[string]outcome
}

// Health is the outcome of recent API requests.
type Health struct {
	// LastSuccess is the last successful request, including the /api probe.
	LastSuccess time.Time
	// LastFailure and FailureCode describe the last failure that shows the
	// API server itself is unusable: transport or TLS errors, a missing token,
	// 401, and errors from the core API. A 5xx or timeout from an aggregated
	// API or a CRD conversion webhook fails only the check that asked.
	LastFailure time.Time
	FailureCode string
	// OKPaths and ForbiddenPaths count resource paths whose latest outcome,
	// within the window passed to Health, was a success or a refusal
	// (403/404). Only refusals everywhere is an RBAC-wide failure; one
	// refusal fails only its own check.
	OKPaths, ForbiddenPaths int
}

type outcome struct {
	ok bool
	at time.Time
}

// Loopback reports whether origin is a plain-HTTP loopback origin such as a
// local `kubectl proxy`. Only such an origin may skip TLS and the token.
func Loopback(origin string) bool {
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "http" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		(u.Path != "" && u.Path != "/") ||
		u.Port() == "" {
		return false
	}
	host := u.Hostname()
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// New returns a client for an HTTPS API origin with a projected service-account
// token and CA bundle, or for a plain-HTTP loopback origin (kubectl proxy),
// which carries no credentials.
func New(base, tokenFile, caFile, version string, timeout time.Duration) (*Client, error) {
	transport := &http.Transport{
		DialContext:           (&net.Dialer{Timeout: timeout, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   timeout,
		ResponseHeaderTimeout: timeout,
		IdleConnTimeout:       90 * time.Second,
		MaxIdleConnsPerHost:   4,
		MaxConnsPerHost:       4,
	}
	client := &Client{
		BaseURL: strings.TrimRight(base, "/"), UserAgent: "argus/" + version,
		HTTP: &http.Client{
			Transport:     transport,
			Timeout:       timeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
	if Loopback(base) {
		return client, nil
	}
	u, err := url.Parse(base)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" ||
		u.Fragment != "" ||
		(u.Path != "" && u.Path != "/") {
		return nil, errors.New(
			"kubernetes API URL must be an HTTPS origin or a plain-HTTP loopback origin",
		)
	}
	ca, err := os.ReadFile(caFile)
	if err != nil {
		return nil, errors.New("read Kubernetes CA file")
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return nil, errors.New("kubernetes CA file contains no certificates")
	}
	transport.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	client.TokenFile = tokenFile
	return client, nil
}

// Health returns the outcome of recent API requests. Permission outcomes
// older than since are ignored, so a success from before a revocation does
// not hide refusals once a check stops at its first refused read.
func (c *Client) Health(since time.Time) Health {
	c.mu.Lock()
	defer c.mu.Unlock()
	h := c.health
	for _, o := range c.paths {
		switch {
		case o.at.Before(since):
		case o.ok:
			h.OKPaths++
		default:
			h.ForbiddenPaths++
		}
	}
	return h
}

// Probe makes one authenticated request to the core API discovery endpoint,
// so the API health stays current between slow check intervals.
func (c *Client) Probe(ctx context.Context) error {
	var discovery map[string]any
	return c.Get(ctx, "/api", &discovery)
}

// coreAPI reports a path served by the API server itself rather than by an
// aggregated API or through a CRD conversion webhook.
func coreAPI(path string) bool {
	return path == "/api" || path == "/version" || strings.HasPrefix(path, "/api/")
}

// resourcePath reports a path whose permission outcome is tracked: every
// resource read, but not the discovery and version endpoints, which any
// authenticated (or anonymous) client may read.
func resourcePath(path string) bool { return path != "/api" && path != "/version" }

// Get decodes one object.
func (c *Client) Get(ctx context.Context, path string, out any) error {
	_, err := c.page(ctx, path, nil, func(data []byte) error { return json.Unmarshal(data, out) })
	return err
}

// maxListBytes bounds one list across all of its pages, as sync_monitor.py did.
const maxListBytes = 32 * 1024 * 1024

// List returns every item of a paginated list from one consistent snapshot.
func List[T any](ctx context.Context, c *Client, path, selector string) ([]T, error) {
	query := url.Values{"limit": {"200"}}
	if selector != "" {
		query.Set("labelSelector", selector)
	}
	var items []T
	seen := map[string]bool{}
	resourceVersion := ""
	total := 0
	for range 100 {
		data, err := c.page(ctx, path, query, nil)
		if err != nil {
			return nil, err
		}
		if total += len(data); total > maxListBytes {
			return nil, &Error{Code: CodeBudget, Path: path}
		}
		var page struct {
			Metadata *struct {
				Continue        string `json:"continue"`
				ResourceVersion string `json:"resourceVersion"`
			} `json:"metadata"`
			Items *[]T `json:"items"`
		}
		if json.Unmarshal(data, &page) != nil || page.Metadata == nil || page.Items == nil {
			return nil, &Error{Code: CodeInvalid, Path: path}
		}
		if resourceVersion != "" && resourceVersion != page.Metadata.ResourceVersion {
			return nil, &Error{Code: CodeInvalid, Path: path}
		}
		resourceVersion = page.Metadata.ResourceVersion
		items = append(items, (*page.Items)...)
		if len(items) > 20000 {
			return nil, &Error{Code: CodeBudget, Path: path}
		}
		next := page.Metadata.Continue
		if next == "" {
			return items, nil
		}
		if seen[next] {
			return nil, &Error{Code: CodeInvalid, Path: path}
		}
		seen[next] = true
		query.Set("continue", next)
	}
	return nil, &Error{Code: CodeBudget, Path: path}
}

// GetConfigMap reads one ConfigMap with its resourceVersion.
func (c *Client) GetConfigMap(ctx context.Context, namespace, name string) (ConfigMap, error) {
	path := configMapPath(namespace, name)
	data, err := c.page(ctx, path, nil, nil)
	if err != nil {
		return ConfigMap{}, err
	}
	return decodeConfigMap(path, data)
}

// UpdateConfigMap replaces data with a PUT conditional on the resourceVersion
// read by GetConfigMap. A concurrent change returns a conflict error. It is
// never retried here: callers re-read and converge.
func (c *Client) UpdateConfigMap(
	ctx context.Context,
	namespace, name string,
	current ConfigMap,
	data map[string]string,
) (ConfigMap, error) {
	path := configMapPath(namespace, name)
	if current.raw == nil || current.ResourceVersion == "" {
		return ConfigMap{}, &Error{Code: CodeClient, Path: path}
	}
	object := make(map[string]json.RawMessage, len(current.raw))
	maps.Copy(object, current.raw)
	encoded, err := json.Marshal(data)
	if err != nil {
		return ConfigMap{}, &Error{Code: CodeClient, Path: path}
	}
	object["data"] = encoded
	body, err := json.Marshal(object)
	if err != nil {
		return ConfigMap{}, &Error{Code: CodeClient, Path: path}
	}
	response, _, err := c.request(ctx, http.MethodPut, path, nil, body, nil)
	if err != nil {
		return ConfigMap{}, err
	}
	return decodeConfigMap(path, response)
}

func (c *Client) record(path string, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.paths == nil {
		c.paths = map[string]outcome{}
	}
	now := time.Now()
	if err == nil {
		c.health.LastSuccess = now
		if resourcePath(path) {
			c.paths[path] = outcome{ok: true, at: now}
		}
		return
	}
	var kerr *Error
	if !errors.As(err, &kerr) {
		return
	}
	switch kerr.Code {
	case CodeClient, CodeConflict:
		// A canceled collection or a lost precondition says nothing about the API.
	case CodeForbidden, CodeNotFound:
		if resourcePath(path) {
			c.paths[path] = outcome{ok: false, at: now}
		}
	case CodeToken, CodeUnauthorized, CodeUnreachable:
		c.health.LastFailure, c.health.FailureCode = now, kerr.Code
	default:
		if coreAPI(path) {
			c.health.LastFailure, c.health.FailureCode = now, kerr.Code
		}
	}
}

func transportError(path string, err error) *Error {
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return &Error{Code: CodeTimeout, Path: path}
	}
	return &Error{Code: CodeUnreachable, Path: path}
}

// ConfigMap is a ConfigMap read for a conditional update. Every field other
// than data is sent back unchanged, so labels and annotations survive a PUT.
type ConfigMap struct {
	Data            map[string]string
	ResourceVersion string
	raw             map[string]json.RawMessage
}

func configMapPath(namespace, name string) string {
	return "/api/v1/namespaces/" + url.PathEscape(namespace) + "/configmaps/" + url.PathEscape(name)
}

func decodeConfigMap(path string, data []byte) (ConfigMap, error) {
	var raw map[string]json.RawMessage
	var view struct {
		Metadata struct {
			ResourceVersion string `json:"resourceVersion"`
		} `json:"metadata"`
		Data map[string]string `json:"data"`
	}
	if json.Unmarshal(data, &raw) != nil || json.Unmarshal(data, &view) != nil ||
		view.Metadata.ResourceVersion == "" {
		return ConfigMap{}, &Error{Code: CodeInvalid, Path: path}
	}
	return ConfigMap{Data: view.Data, ResourceVersion: view.Metadata.ResourceVersion, raw: raw}, nil
}

func (c *Client) page(
	ctx context.Context,
	path string,
	query url.Values,
	decode func([]byte) error,
) ([]byte, error) {
	for attempt := range 3 {
		data, retry, err := c.request(ctx, http.MethodGet, path, query, nil, decode)
		if err == nil || !retry || attempt == 2 {
			return data, err
		}
		jitter, jitterErr := rand.Int(rand.Reader, big.NewInt(100))
		if jitterErr != nil {
			jitter = big.NewInt(0)
		}
		delay := (100 * time.Millisecond << attempt) + time.Duration(
			jitter.Int64(),
		)*time.Millisecond
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, &Error{Code: CodeOf(ctx.Err()), Path: path}
		case <-timer.C:
		}
	}
	return nil, &Error{Code: CodeUnreachable, Path: path}
}

func (c *Client) request(
	ctx context.Context,
	method, path string,
	query url.Values,
	body []byte,
	decode func([]byte) error,
) ([]byte, bool, error) {
	data, retry, err := c.doRequest(ctx, method, path, query, body, decode)
	c.record(path, err)
	return data, retry, err
}

// newRequest builds an API request, refreshing the projected token.
func (c *Client) newRequest(
	ctx context.Context,
	method, path string,
	query url.Values,
	body []byte,
) (*http.Request, error) {
	target := c.BaseURL + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		return nil, &Error{Code: CodeClient, Path: path}
	}
	if c.TokenFile != "" {
		// Projected service-account tokens rotate independently of the process.
		token, err := os.ReadFile(c.TokenFile)
		if err != nil || strings.TrimSpace(string(token)) == "" {
			return nil, &Error{Code: CodeToken, Path: path}
		}
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", c.UserAgent)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return req, nil
}

// statusError maps a failed response status to a retryable API error.
func statusError(path string, status int) (bool, *Error) {
	retry := status == http.StatusTooManyRequests || status >= 500 ||
		status == http.StatusUnauthorized
	code := CodeHTTP
	switch status {
	case http.StatusForbidden:
		code = CodeForbidden
	case http.StatusUnauthorized:
		code = CodeUnauthorized
	case http.StatusNotFound:
		code = CodeNotFound
	case http.StatusConflict:
		code = CodeConflict
	}
	return retry, &Error{Code: code, Status: status, Path: path}
}

func (c *Client) doRequest(
	ctx context.Context,
	method, path string,
	query url.Values,
	body []byte,
	decode func([]byte) error,
) ([]byte, bool, error) {
	req, err := c.newRequest(ctx, method, path, query, body)
	if err != nil {
		return nil, false, err
	}
	response, err := c.HTTP.Do(req)
	if err != nil {
		if cause := ctx.Err(); cause != nil {
			return nil, false, &Error{Code: CodeOf(cause), Path: path}
		}
		return nil, true, transportError(path, err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		retry, apiErr := statusError(path, response.StatusCode)
		return nil, retry, apiErr
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, 16*1024*1024+1))
	if cause := ctx.Err(); cause != nil {
		return nil, false, &Error{Code: CodeOf(cause), Path: path}
	}
	if len(data) > 16*1024*1024 {
		return nil, false, &Error{Code: CodeBudget, Path: path}
	}
	if err != nil {
		return nil, ctx.Err() == nil, transportError(path, err)
	}
	if decode != nil && decode(data) != nil {
		return nil, false, &Error{Code: CodeInvalid, Path: path}
	}
	return data, false, nil
}
