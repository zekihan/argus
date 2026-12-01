package probe

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zekihan/argus/internal/result"
)

type probeClock struct {
	systemClock

	now time.Time
}

func (c probeClock) Now() time.Time { return c.now }

func TestOAuthCache(t *testing.T) {
	var tokenCalls, targetCalls atomic.Int32
	initialSecret := "initial-secret:+"
	var wantSecret atomic.Pointer[string]
	var response atomic.Int32
	wantSecret.Store(&initialSecret)
	response.Store(http.StatusOK)
	server, ca := tlsFixture(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/token" {
			n := tokenCalls.Add(1)
			id, secret, ok := req.BasicAuth()
			if !ok || !isOAuthForm(req) || id != url.QueryEscape("probe client") ||
				secret != url.QueryEscape(*wantSecret.Load()) {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			fmt.Fprintf(w, `{"access_token":"token-%d","expires_in":120,"token_type":"Bearer"}`, n)
			return
		}
		targetCalls.Add(1)
		if req.URL.Path != "/target" ||
			req.Header.Get("Authorization") != fmt.Sprintf("Bearer token-%d", tokenCalls.Load()) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(int(response.Load()))
	}), nil, false)
	secretFile := writeProbeFile(t, "client-secret", []byte(*wantSecret.Load()))
	client, err := NewOAuth2Client(OAuth2Config{
		TokenURL: server.URL + "/token", AllowedURLs: []string{server.URL + "/target"}, CAFile: ca,
		ClientIDFile:     writeProbeFile(t, "client-id", []byte("probe client")),
		ClientSecretFile: secretFile, Scopes: []string{"authz", "health"},
	})
	if err != nil {
		t.Fatal(err)
	}
	p, err := NewHTTP(
		HTTPConfig{URL: server.URL + "/target", CAFile: ca, OAuth2: client},
		nil, nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	run := func(after time.Duration, wantCalls int32, wantAuth string) {
		t.Helper()
		now := start.Add(after)
		got := p(t.Context(), Attempt{StartedAt: now, Clock: probeClock{now: now}})
		expectDimensions(t, got, map[string]string{dimAuth: wantAuth})
		if tokenCalls.Load() != wantCalls {
			t.Errorf("at %s token requests = %d, want %d", after, tokenCalls.Load(), wantCalls)
		}
	}
	run(0, 1, result.OK)
	run(59*time.Second, 1, result.OK)
	run(time.Minute, 2, result.OK)
	wantSecret.Store(new("secret-rotated"))
	replaceProbeFile(t, secretFile, []byte("secret-rotated\n"))
	run(61*time.Second, 3, result.OK)
	response.Store(http.StatusUnauthorized)
	run(62*time.Second, 3, unauthorized)
	response.Store(http.StatusOK)
	run(63*time.Second, 4, result.OK)
	if targetCalls.Load() != 6 {
		t.Errorf("target requests = %d, want 6", targetCalls.Load())
	}
	checkOAuthTargetVariants(t, client, server.URL)
}

func checkOAuthTargetVariants(t *testing.T, client *OAuth2Client, base string) {
	t.Helper()
	for _, suffix := range []string{"/target/", "/target?", "/target?x=1", "/target#fragment", "/%74arget"} {
		if _, err := NewHTTP(HTTPConfig{URL: base + suffix, OAuth2: client}, nil, nil); err == nil {
			t.Errorf("allowed a target variant %s", suffix)
		}
	}
	_, code := client.token(t.Context(), Attempt{}, base+"/target?x=1")
	if code != "auth_target_denied" {
		t.Errorf("unlisted OAuth token request = %s", code)
	}
}

func isOAuthForm(req *http.Request) bool {
	return req.Method == http.MethodPost && req.FormValue("grant_type") == "client_credentials" &&
		req.FormValue("scope") == "authz health"
}

func TestOAuthFailuresAndRedirects(t *testing.T) {
	const fixtureMarker = "oauth-fixture-secret"
	var forbiddenCalls atomic.Int32
	server, ca := tlsFixture(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/redirect-token":
			w.Header().Set("Location", "/unexpected")
			w.WriteHeader(http.StatusTemporaryRedirect)
			_, _ = io.WriteString(w, fixtureMarker)
		case "/bad-token":
			_, _ = io.WriteString(w, fixtureMarker)
		case "/token":
			_, _ = io.WriteString(
				w,
				`{"access_token":"oauth-fixture-secret","expires_in":7200,"token_type":"Bearer"}`,
			)
		case "/target":
			if req.Header.Get("Authorization") != okBearer+fixtureMarker {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.Header().Set("Location", "/unexpected")
			w.WriteHeader(http.StatusTemporaryRedirect)
		default:
			forbiddenCalls.Add(1)
		}
	}), nil, false)
	for _, tc := range []struct {
		path, auth, status string
	}{
		{"/redirect-token", "token_rejected", result.NA},
		{"/bad-token", "invalid_token_response", result.NA},
		{"/token", result.OK, "unexpected_status(307)"},
		{"/untrusted", tokenUnavailable, result.NA},
		{"/no-secret", "credentials_unavailable", result.NA},
	} {
		t.Run(tc.path, func(t *testing.T) {
			options := OAuth2Config{
				TokenURL:         server.URL + tc.path,
				AllowedURLs:      []string{server.URL + "/target"},
				CAFile:           ca,
				ClientIDFile:     writeProbeFile(t, "client-id", []byte("probe")),
				ClientSecretFile: writeProbeFile(t, "client-secret", []byte(fixtureMarker)),
			}
			if tc.path == "/untrusted" {
				options.CAFile = ""
			}
			if tc.path == "/no-secret" {
				options.ClientSecretFile = filepath.Join(t.TempDir(), "missing")
			}
			client, err := NewOAuth2Client(options)
			if err != nil {
				t.Fatal(err)
			}
			got := httpSample(
				t,
				HTTPConfig{URL: server.URL + "/target", CAFile: ca, OAuth2: client},
			)
			expectDimensions(t, got, map[string]string{dimAuth: tc.auth, dimStatus: tc.status})
			if strings.Contains(fmt.Sprint(got), fixtureMarker) {
				t.Fatal("OAuth credential or response body in result")
			}
		})
	}
	if forbiddenCalls.Load() != 0 {
		t.Errorf("sent %d unexpected requests", forbiddenCalls.Load())
	}
}

func TestServiceAccountExactTarget(t *testing.T) {
	var calls atomic.Int32
	var wantToken atomic.Pointer[string]
	initialToken := "first-service-token"
	wantToken.Store(&initialToken)
	server, ca := tlsFixture(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		calls.Add(1)
		if req.Host != "api.internal:6443" || req.TLS.ServerName != "example.com" ||
			req.URL.RequestURI() != "/readyz" ||
			req.Header.Get("Authorization") != okBearer+*wantToken.Load() {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_, _ = io.WriteString(w, "ok")
	}), nil, false)
	const apiOrigin = "https://api.internal:6443"
	token := writeProbeFile(t, "service-token", []byte(*wantToken.Load()))
	options := ServiceAccountConfig{TokenFile: token, CAFile: ca, Targets: []ServiceAccountTarget{
		{
			Origin: apiOrigin,
			Dial:   server.Listener.Addr().String(),
			SAN:    "example.com",
			Path:   "/readyz",
		},
	}}
	cfg := HTTPConfig{
		URL: apiOrigin + "/readyz", Body: []BodyAssertion{{Text: new("ok")}},
		CertMinDays: 30, ServiceAccount: &options,
	}
	p, err := NewHTTP(cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		dimResolve: result.NA, dimConnect: result.OK, dimTLS: result.OK, dimCertificate: result.OK,
		dimAuth: result.OK, dimStatus: result.OK, dimBody: result.OK,
	}
	expectDimensions(t, executeProbe(t, p), want)
	wantToken.Store(new("rotated-service-token"))
	replaceProbeFile(t, token, []byte("rotated-service-token\n"))
	expectDimensions(t, executeProbe(t, p), want)
	for _, target := range []string{
		apiOrigin + "/readyz?", apiOrigin + "/readyz?verbose", apiOrigin + "/readyz/",
		apiOrigin + "/%72eadyz", "https://api.internal/readyz", "http://api.internal:6443/readyz",
	} {
		cfg.URL = target
		if _, err := NewHTTP(cfg, nil, nil); err == nil {
			t.Errorf("allowed service account URL %s", target)
		}
	}
	cfg.URL = apiOrigin + "/readyz"
	options.Targets[0].SAN = "untrusted.example"
	expectDimensions(t, httpSample(t, cfg), map[string]string{
		dimTLS: handshakeFailed, dimCertificate: "invalid_certificate", dimAuth: result.NA,
	})
	if calls.Load() != 2 {
		t.Errorf("Kubernetes target calls = %d, want 2", calls.Load())
	}
}

func writeIdentity(t *testing.T, files IdentityFiles, name string) {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cert := x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: name},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, &cert, &cert, public, private)
	if err != nil {
		t.Fatal(err)
	}
	key, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		t.Fatal(err)
	}
	replaceProbeFile(
		t,
		files.CertFile,
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
	)
	replaceProbeFile(
		t,
		files.KeyFile,
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}),
	)
}

func TestIdentityRotationAndRedirectBoundary(t *testing.T) {
	var wantIdentity atomic.Value
	wantIdentity.Store("first")
	server, ca := tlsFixture(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if len(req.TLS.PeerCertificates) != 1 ||
			req.TLS.PeerCertificates[0].Subject.CommonName != wantIdentity.Load() {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch req.URL.Path {
		case "/":
			w.Header().Set("Location", "/check")
			w.WriteHeader(http.StatusFound)
		case "/cross":
			w.Header().Set("Location", "https://example.net/other")
			w.WriteHeader(http.StatusFound)
		case "/denied":
			w.WriteHeader(http.StatusForbidden)
		}
	}), &tls.Config{ClientAuth: tls.RequireAnyClientCert}, false)
	dir := t.TempDir()
	files := IdentityFiles{
		CertFile: filepath.Join(dir, "cert.pem"),
		KeyFile:  filepath.Join(dir, "key.pem"),
	}
	writeIdentity(t, files, "first")
	cfg := HTTPConfig{URL: server.URL, CAFile: ca, Identity: &files}
	p, err := NewHTTP(cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{dimAuth: result.OK, dimStatus: result.OK}
	expectDimensions(t, executeProbe(t, p), want)
	wantIdentity.Store("second")
	writeIdentity(t, files, "second")
	expectDimensions(t, executeProbe(t, p), want)
	cfg.URL = server.URL + "/cross"
	expectDimensions(t, httpSample(t, cfg), map[string]string{dimStatus: "redirect_off_origin"})
	cfg.URL = server.URL + "/denied"
	expectDimensions(
		t,
		httpSample(t, cfg),
		map[string]string{dimStatus: "unexpected_status(403)", dimAuth: "forbidden"},
	)
	cfg.Status = []int{http.StatusForbidden}
	expectDimensions(t, httpSample(t, cfg), want)
	replaceProbeFile(t, files.CertFile, []byte("client-identity-secret"))
	expectDimensions(t, executeProbe(t, p), map[string]string{dimAuth: "identity_unavailable"})
}

func TestAuthenticatedProbeCannotOverrideServerName(t *testing.T) {
	oauth, err := NewOAuth2Client(OAuth2Config{ //nolint:gosec // Paths, not credentials.
		TokenURL: "https://auth.example/token", ClientIDFile: "/id",
		ClientSecretFile: "/secret", AllowedURLs: []string{"https://allowed.example/target"},
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg := HTTPConfig{
		URL: "https://allowed.example/target", Redirects: "none",
		ServerName: "other.example", OAuth2: oauth,
	}
	if _, err := NewHTTP(cfg, nil, nil); err == nil {
		t.Fatal("a token could reach a server proving another name")
	}
	cfg.ServerName = "ALLOWED.example"
	if _, err := NewHTTP(cfg, nil, nil); err != nil {
		t.Fatal("the URL's own host was rejected:", err)
	}
	cfg.Headers = http.Header{"authorization": {"Bearer fixture-invalid"}}
	if _, err := NewHTTP(cfg, nil, nil); err == nil {
		t.Fatal("accepted a literal authorization header with OAuth")
	}
	cfg.Headers = nil
	cfg.Redirects = follow
	if _, err := NewHTTP(cfg, nil, nil); err == nil {
		t.Fatal("explicit authenticated redirect was allowed")
	}
}
