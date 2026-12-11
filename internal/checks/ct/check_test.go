package ct

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zekihan/argus/internal/config"
	"github.com/zekihan/argus/internal/result"
	"github.com/zekihan/argus/internal/runner"
	"github.com/zekihan/argus/internal/store"
)

const (
	leak    = "ghp_leakedCredentialShouldNeverAppear"
	letsEnc = "Let's Encrypt"
)

var start = time.Date(2026, time.December, 1, 12, 0, 0, 0, time.UTC)

func hash(seed string) string { return strings.Repeat(seed, 64)[:64] }

// issuance builds a Cert Spotter v1 issuance object.
func issuance(id, cert, key, issuer string, names ...string) map[string]any {
	if names == nil {
		names = []string{}
	}
	return map[string]any{
		"id":            id,
		"tbs_sha256":    hash("f"),
		"cert_sha256":   cert,
		"pubkey_sha256": key,
		"dns_names":     names,
		"issuer": map[string]any{
			"friendly_name": issuer, "name": "C=US, O=" + leak, "pubkey_sha256": hash("e"),
		},
		"not_before": "2026-11-01T00:00:00Z",
		"not_after":  "2027-01-30T00:00:00Z",
		"revoked":    false,
	}
}

// fakeAPI serves pages keyed by the after parameter: "" is the first page.
type fakeAPI struct {
	mu       sync.Mutex
	pages    map[string][]map[string]any
	requests []url.Values
	auth     []string
	// respond overrides the response for every request when set.
	respond func(w http.ResponseWriter) bool
}

func (f *fakeAPI) handle(t *testing.T) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, req *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if req.Host != apiHost || req.URL.Path != issuancesPath || req.Method != http.MethodGet {
			t.Errorf("unexpected request %s %s%s", req.Method, req.Host, req.URL.Path)
		}
		query := req.URL.Query()
		f.requests = append(f.requests, query)
		f.auth = append(f.auth, req.Header.Get("Authorization"))
		if f.respond != nil && f.respond(w) {
			return
		}
		page, ok := f.pages[query.Get("after")]
		if !ok || len(page) == 0 {
			w.Header().Set("Retry-After", "3600")
			page = []map[string]any{}
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(page); err != nil {
			t.Error(err)
		}
	}
}

func (f *fakeAPI) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

type fixture struct {
	t      *testing.T
	api    *fakeAPI
	db     *store.Store
	path   string
	cfg    config.CT
	check  *Check
	server *httptest.Server
	now    time.Time
}

func newFixture(t *testing.T, cfg config.CT) *fixture {
	t.Helper()
	path := filepath.Join(t.TempDir(), "argus.db")
	f := &fixture{
		t: t, api: &fakeAPI{pages: map[string][]map[string]any{}}, path: path, now: start,
	}
	f.cfg = cfg
	f.open()
	f.server = httptest.NewServer(f.api.handle(t))
	t.Cleanup(f.server.Close)
	f.restart()
	return f
}

func (f *fixture) open() {
	f.t.Helper()
	db, err := store.Open(f.t.Context(), f.path, false, nil)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { _ = db.Close(f.t.Context()) })
	f.db = db
}

// restart builds a fresh check, as a process restart does.
func (f *fixture) restart() {
	f.t.Helper()
	server := f.server
	local, err := url.Parse(server.URL)
	if err != nil {
		f.t.Fatal(err)
	}
	f.check = New(f.cfg, f.db, 3*time.Second)
	f.check.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Scheme != "https" {
			return nil, fmt.Errorf("unexpected scheme %s", req.URL.Scheme)
		}
		localReq := req.Clone(req.Context())
		localReq.Host = req.URL.Host
		localReq.URL.Scheme, localReq.URL.Host = local.Scheme, local.Host
		return server.Client().Transport.RoundTrip(localReq)
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func (f *fixture) collect() (result.Collection, error) {
	f.t.Helper()
	collections, err := f.check.Collect(f.t.Context(), func() time.Time { return f.now })
	if err != nil {
		return result.Collection{}, err
	}
	if len(collections) != 1 {
		f.t.Fatalf("collections=%d", len(collections))
	}
	return collections[0], nil
}

func (f *fixture) mustCollect() result.Collection {
	f.t.Helper()
	c, err := f.collect()
	if err != nil {
		f.t.Fatal(err)
	}
	return c
}

func (f *fixture) advance(d time.Duration) { f.now = f.now.Add(d) }

func (f *fixture) recordKey(key string) {
	f.t.Helper()
	if err := f.db.RecordCTKeys(f.t.Context(), []string{key}, f.now); err != nil {
		f.t.Fatal(err)
	}
}

func baseConfig() config.CT {
	return config.CT{
		Domains:             []string{"example.com"},
		MaxPagesPerPoll:     5,
		KeyGraceSeconds:     3 * 3600,
		MaxStalenessSeconds: 4 * 3600,
		CloudflareIssuers:   []string{letsEnc, "Google Trust Services", "SSL.com"},
		CloudflareNames:     []string{"example.com", "*.example.com", "www.example.com"},
	}
}

func targets(c result.Collection) []string {
	out := make([]string, 0, len(c.Items))
	for _, item := range c.Items {
		out = append(out, item.Target)
	}
	return out
}

func requireTargets(t *testing.T, c result.Collection, want ...string) {
	t.Helper()
	got := targets(c)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("items=%v, want %v", got, want)
	}
}

func requireResult(t *testing.T, c result.Collection, target, dimension, want string) {
	t.Helper()
	item, ok := c.Find(target)
	if got := item.Results[dimension]; !ok || got != want {
		t.Fatalf("%s/%s=%q, want %q", target, dimension, got, want)
	}
}

func requireCode(t *testing.T, err error, want string) {
	t.Helper()
	if failure, ok := errors.AsType[*runner.FailureError](err); !ok || failure.Code != want {
		t.Fatalf("err=%v, want %s", err, want)
	}
}

func as[T any](t *testing.T, v any) T {
	t.Helper()
	x, ok := v.(T)
	if !ok {
		t.Fatalf("%v is %T", v, v)
	}
	return x
}
