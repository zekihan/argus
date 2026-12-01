package probe

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zekihan/argus/internal/result"
)

func writeProbeFile(t *testing.T, name string, data []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	replaceProbeFile(t, path, data)
	return path
}

func replaceProbeFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func tlsFixture(
	t *testing.T,
	handler http.Handler,
	config *tls.Config,
	h2 bool,
) (*httptest.Server, string) {
	t.Helper()
	server := httptest.NewUnstartedServer(handler)
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.TLS, server.EnableHTTP2 = config, h2
	server.StartTLS()
	t.Cleanup(server.Close)
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	return server, writeProbeFile(t, "ca.pem", ca)
}

func executeProbe(t *testing.T, probe Probe) map[string]string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	return probe(ctx, Attempt{StartedAt: time.Now()})
}

func httpSample(t *testing.T, config HTTPConfig) map[string]string {
	t.Helper()
	probe, err := NewHTTP(config, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return executeProbe(t, probe)
}

func expectDimensions(t *testing.T, actual, expected map[string]string) {
	t.Helper()
	for dim, want := range expected {
		if actual[dim] != want {
			t.Errorf("%s = %q, want %q (dimensions: %v)", dim, actual[dim], want, actual)
		}
	}
}

func TestHTTPConnectToAndHTTP2(t *testing.T) {
	var connections atomic.Int32
	server, ca := tlsFixture(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if !strings.HasPrefix(req.Host, "example.com:") || req.ProtoMajor != 2 ||
			req.TLS.ServerName != "example.com" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if req.Method != http.MethodPost || req.Header.Get("X-Probe") != "marker" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		data, err := io.ReadAll(req.Body)
		if err != nil || string(data) != "payload" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		connections.Add(1)
		_, _ = io.WriteString(w, `{"data":{"pong":true}}`)
	}), nil, true)
	host, port, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	cfg := HTTPConfig{
		URL:       "https://example.com:" + port + "/path",
		ConnectTo: host,
		IPFamily:  "4",
		CAFile:    ca, CertMinDays: 1,
		Method:      http.MethodPost,
		RequestBody: "payload",
		Headers:     http.Header{"X-Probe": {"marker"}},
		Body:        []BodyAssertion{{Path: "data.pong", Equals: json.RawMessage("true")}},
	}
	probe, err := NewHTTP(cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		expectDimensions(t, executeProbe(t, probe), map[string]string{
			dimResolve: result.NA, dimConnect: result.OK, dimTLS: result.OK,
			dimCertificate: result.OK, dimStatus: result.OK, dimBody: result.OK,
		})
	}
	if connections.Load() != 2 {
		t.Fatalf("got %d successful requests", connections.Load())
	}
}

func TestHTTPSPhaseTimings(t *testing.T) {
	fixture, ca := tlsFixture(t, http.NotFoundHandler(), nil, false)
	synctest.Test(t, func(t *testing.T) {
		resolver := resolveFunc(func(context.Context, string, string) ([]netip.Addr, error) {
			<-time.After(2 * time.Millisecond)
			return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
		})
		cfg := &tls.Config{Certificates: fixture.TLS.Certificates, MinVersion: tls.VersionTLS12}
		dialer := probeDialFunc(func(ctx context.Context, _, _ string) (net.Conn, error) {
			<-time.After(4 * time.Millisecond)
			client, peer := net.Pipe()
			go serveTimedHTTPS(ctx, peer, cfg)
			return client, nil
		})
		opts := TLSOptions{CAFile: ca}
		check, err := NewHTTP(HTTPConfig{
			URL: "https://example.com/", TLSOptions: opts,
			Body: []BodyAssertion{{Text: new("ok")}},
		}, resolver, dialer)
		if err != nil {
			t.Fatal(err)
		}
		attempt := Attempt{StartedAt: time.Now(), details: &Details{}}
		expectDimensions(t, check(t.Context(), attempt), map[string]string{
			dimResolve: result.OK, dimConnect: result.OK, dimTLS: result.OK,
			dimStatus: result.OK, dimBody: result.OK,
		})
		timings := attempt.details.Timings
		for _, phase := range []struct {
			name string
			got  *float64
			want float64
		}{
			{"resolve", timings.ResolveMS, 2},
			{"connect", timings.ConnectMS, 4},
			{"tls", timings.TLSMS, 8},
			{"response", timings.ResponseMS, 48},
		} {
			if phase.got == nil || *phase.got != phase.want {
				t.Errorf("%s timing = %v, want %g ms", phase.name, phase.got, phase.want)
			}
		}
		if elapsed := attempt.Elapsed(); elapsed != 62*time.Millisecond {
			t.Errorf("elapsed = %s, want sum of phases (62ms)", elapsed)
		}
	})
}

func serveTimedHTTPS(ctx context.Context, peer net.Conn, cfg *tls.Config) {
	defer peer.Close()
	<-time.After(8 * time.Millisecond)
	wire := tls.Server(peer, cfg)
	if err := wire.HandshakeContext(ctx); err != nil {
		return
	}
	req, err := http.ReadRequest(bufio.NewReader(wire))
	if err != nil {
		return
	}
	_ = req.Body.Close()
	<-time.After(16 * time.Millisecond)
	_, _ = io.WriteString(wire, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\n")
	<-time.After(32 * time.Millisecond)
	_, _ = io.WriteString(wire, "ok")
}

func TestHTTPRedirects(t *testing.T) {
	var externalCalls atomic.Int32
	external := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		externalCalls.Add(1)
		if req.Header.Get("X-Literal") != "" || req.Header.Get("Authorization") != "" ||
			req.Header.Get("Cookie") != "" {
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(external.Close)
	server, ca := tlsFixture(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/same":
			w.Header().Set("Location", "/check")
		case "/away":
			w.Header().Set("Location", external.URL)
		case "/invalid":
			w.Header().Set("Location", "https://fake-secret:fake-secret@example.com")
		case "/loop":
			w.Header().Set("Location", "/loop")
		case "/check":
			if req.Header.Get("X-Literal") != "must-stay-on-origin" ||
				req.Header.Get(
					"Authorization",
				) != "Bearer fixture-invalid" || req.Header.Get("Cookie") != "fixture=invalid" {
				w.WriteHeader(http.StatusBadRequest)
			}
			return
		}
		w.WriteHeader(http.StatusFound)
	}), nil, false)
	for _, tt := range []struct {
		path, redirects, status string
	}{
		{"/same", follow, result.OK},
		{"/away", follow, result.OK},
		{"/invalid", follow, "invalid_redirect"},
		{"/loop", follow, "too_many_redirects"},
		{"/away", noRedirect, "unexpected_status(302)"},
	} {
		cfg := HTTPConfig{
			URL: server.URL + tt.path, CAFile: ca, Redirects: tt.redirects,
			Headers: http.Header{
				"X-Literal":     {"must-stay-on-origin"},
				"Authorization": {"Bearer fixture-invalid"},
				"Cookie":        {"fixture=invalid"},
			},
		}
		expectDimensions(t, httpSample(t, cfg), map[string]string{dimStatus: tt.status})
	}
	if externalCalls.Load() != 1 {
		t.Fatalf("external redirect ran %d times", externalCalls.Load())
	}
}

func TestHTTPBodies(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/large":
			_, _ = io.WriteString(w, strings.Repeat("x", maxBody+1))
		case "/short":
			w.Header().Set("Content-Length", "100")
			_, _ = io.WriteString(w, "secret-that-must-not-appear")
		case "/html":
			_, _ = io.WriteString(w, "<html>secret-that-must-not-appear</html>")
		case "/text":
			_, _ = io.WriteString(w, "  ok\n")
		default:
			_, _ = io.WriteString(
				w,
				`{"hostname":"host","headers":{"X-Test":["mark"]},"active":true,"updated":"2026-11-01T00:00:00Z"}`,
			)
		}
	}))
	t.Cleanup(server.Close)
	absent := BodyAssertion{Path: "headers.Authorization", Exists: new(false)}
	present := BodyAssertion{Path: "hostname", Exists: new(true)}
	jsonAssertions := []BodyAssertion{
		present,
		absent,
		{Path: "active", Equals: json.RawMessage("true")},
		{Path: "headers.X-Test[0]", NotEquals: json.RawMessage(`"other"`)},
		{Path: "headers.X-Test", Contains: json.RawMessage(`"mark"`)},
		{
			Path:  "hostname",
			OneOf: []json.RawMessage{json.RawMessage(`"host"`), json.RawMessage(`"HOST"`)},
		},
	}
	text := "ok"
	for _, tt := range []struct {
		path, mode, want string
		assertions       []BodyAssertion
	}{
		{"/", "", result.OK, jsonAssertions},
		{"/", "", "mismatch(active)", []BodyAssertion{{Path: "active", Equals: json.RawMessage(`"true"`)}}},
		{"/", "", "mismatch(headers.X-Test[0])", []BodyAssertion{{Path: "headers.X-Test[0]", NotEquals: json.RawMessage(`"mark"`)}}},
		{"/", "", "missing(headers.Missing)", []BodyAssertion{{Path: "headers.Missing", NotEquals: json.RawMessage(`"mark"`)}}},
		{"/html", "", "invalid_json", []BodyAssertion{absent}},
		{"/html", "allow", result.OK, []BodyAssertion{absent}},
		{"/html", "allow", "missing(hostname)", []BodyAssertion{present, absent}},
		{"/large", "", codeTooLarge, []BodyAssertion{present}},
		{"/short", "", codeBodyFailed, []BodyAssertion{absent}},
		{"/text", "", result.OK, []BodyAssertion{{Text: &text}}},
		{"/text", "", codeMismatch, []BodyAssertion{{Text: new("other")}}},
	} {
		t.Run(tt.path+"/"+tt.want, func(t *testing.T) {
			got := httpSample(
				t,
				HTTPConfig{URL: server.URL + tt.path, NonJSON: tt.mode, Body: tt.assertions},
			)
			expectDimensions(t, got, map[string]string{dimStatus: result.OK, dimBody: tt.want})
			if strings.Contains(fmt.Sprint(got), "secret-that-must-not-appear") {
				t.Fatal("body text in result")
			}
		})
	}
}

func TestBodyMaxAge(t *testing.T) {
	assertions, err := compileBody([]BodyAssertion{{Path: "[0].updatedAt", MaxAgeSeconds: 300}})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, time.November, 1, 0, 0, 0, 0, time.UTC)
	for _, age := range []time.Duration{-61 * time.Second, -time.Minute, 0, 5 * time.Minute, 5*time.Minute + time.Second} {
		body := []byte(fmt.Sprintf(`[{"updatedAt":%q}]`, now.Add(-age).Format(time.RFC3339)))
		want := result.OK
		if age < -time.Minute || age > 5*time.Minute {
			want = "mismatch([0].updatedAt)"
		}
		if got := checkBody(body, assertions, false, now); got != want {
			t.Errorf("age %v = %s, want %s", age, got, want)
		}
	}
}

func TestHTTPMalformedResponseDoesNotLeak(t *testing.T) {
	listener := probeListener(t)
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(time.Second))
		var request [512]byte
		_, _ = conn.Read(request[:])
		_, _ = io.WriteString(conn, "HTTP/1.1 header-secret-to-redact\r\n\r\n")
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		<-done
	})
	got := httpSample(t, HTTPConfig{
		URL:     "http://" + listener.Addr().String(),
		Headers: http.Header{"X-Marker": {"fixture-request-header"}},
	})
	expectDimensions(t, got, map[string]string{dimConnect: result.OK, dimStatus: "request_failed"})
}

func TestHTTPOptions(t *testing.T) {
	const base = "https://example.com"
	for _, opts := range []HTTPConfig{
		{URL: base, Method: http.MethodPut},
		{URL: base, RequestBody: "unexpected input"},
		{URL: base, NonJSON: "ignore"},
		{URL: "https://user:secret@example.com"}, //nolint:gosec // Synthetic URL used to verify rejection.
		{URL: base, Headers: http.Header{"authorization": {"Bearer fixture-invalid"}}, ServiceAccount: &ServiceAccountConfig{}},
		{URL: base, Headers: http.Header{"Host": {"fixture"}}},
		{URL: base, Headers: http.Header{"Content-Length": {"1"}}},
		{URL: base, Headers: http.Header{"Transfer-Encoding": {"chunked"}}},
		{URL: base, Headers: http.Header{"Proxy-Authorization": {"Bearer fixture-invalid"}}},
		{URL: base, Headers: http.Header{"X-Literal": {"invalid\x01value"}}},
		{URL: base, Status: []int{999}},
		{URL: base, ClientCertRequired: true, Identity: &IdentityFiles{CertFile: "cert", KeyFile: "key"}},
		{URL: base, Body: []BodyAssertion{{Path: "invalid..path", Exists: new(true)}}},
		{URL: base, Body: []BodyAssertion{{Path: "field", Exists: new(true), Equals: json.RawMessage("true")}}},
	} {
		if _, err := NewHTTP(opts, nil, nil); err == nil {
			t.Error("accepted invalid HTTP options")
		}
	}
}
