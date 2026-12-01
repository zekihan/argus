package main

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zekihan/argus/internal/config"
	"github.com/zekihan/argus/internal/probe"
	"github.com/zekihan/argus/internal/result"
)

func TestAccessProbeFixtures(t *testing.T) {
	var echoSpoofedHeaders atomic.Bool
	server := httptest.NewTLSServer(
		http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			serveAccessFixture(w, req, echoSpoofedHeaders.Load())
		}),
	)
	t.Cleanup(server.Close)
	path := writeAccessFixtureConfig(t, server)
	logger := slog.New(slog.DiscardHandler)
	if err := run(
		[]string{"serve", "-config", path, "-check-config"},
		io.Discard,
		logger,
	); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	items := cfg.Probes.Groups()[0].Items
	if len(items) != 3 {
		t.Fatalf("loaded %d access probes, want 3", len(items))
	}
	for _, item := range items {
		t.Run(item.Name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			probeResult := item.Run(ctx, probe.Attempt{StartedAt: time.Now()})
			for dimension, code := range probeResult {
				if !result.Healthy(code) {
					t.Errorf("%s = %s", dimension, code)
				}
			}
			if item.Name == "bearer-header-stripping" {
				echoSpoofedHeaders.Store(true)
				defer echoSpoofedHeaders.Store(false)
				got := item.Run(ctx, probe.Attempt{StartedAt: time.Now()})
				if got["body"] != "mismatch(headers.Cookie)" {
					t.Errorf("forwarded cookie result = %v", got)
				}
			}
		})
	}
}

// The fixture changes origins and trust so the frozen checks run against local HTTPS.
func writeAccessFixtureConfig(t *testing.T, server *httptest.Server) string {
	t.Helper()
	dir := t.TempDir()
	write := func(name string, data []byte) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	ca := write(
		"ca.pem",
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}),
	)
	raw, err := os.ReadFile("testdata/probes-access.json")
	if err != nil {
		t.Fatal(err)
	}
	group := strings.NewReplacer(
		"https://auth.${DOMAIN}", server.URL,
		"https://whoami-cluster-1.${DOMAIN}", server.URL,
		"FIXTURE_CA", ca,
	).Replace(string(raw))
	files := map[string]any{"probes": map[string]any{
		"groupFiles": []string{write("probes-access.json", []byte(group))},
		"userAgent":  "gatus-access-fixture",
		"oauth2": map[string]probe.OAuth2Config{
			"authelia": {
				TokenURL: server.URL + "/api/oidc/token", CAFile: ca,
				ClientIDFile:     write("client-id", []byte("fixture-client")),
				ClientSecretFile: write("client-secret", []byte("fixture-secret")),
				Scopes:           []string{"authelia.bearer.authz"},
				AllowedURLs:      []string{server.URL + "/machine-probes/whoami-api"},
			},
		},
	}}
	configJSON, err := json.Marshal(files)
	if err != nil {
		t.Fatal(err)
	}
	return write("config.json", configJSON)
}

func serveAccessFixture(w http.ResponseWriter, req *http.Request, echoSpoofedHeaders bool) {
	if req.URL.Path == "/api/oidc/token" {
		serveAccessToken(w, req)
		return
	}
	if req.Method != http.MethodGet || req.UserAgent() != "gatus-access-fixture" ||
		req.Header.Get("Cache-Control") != "no-cache" || req.Header.Get("Pragma") != "no-cache" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	want := map[string]string{}
	status, body := http.StatusUnauthorized, ""
	switch req.URL.Path {
	case "/api":
		want["Cookie"] = "__Secure-gatehouse-session-admin=invalid"
		body = "session rejected"
	case "/machine-probes/whoami-api":
		want["Authorization"] = "Bearer fixture-token"
		want["Cookie"] = "authelia_session=gatus-old-cookie; authelia_session_auth=gatus-cookie-probe; _oauth2_proxy_admin=gatus-proxy-cookie"
		want["X-Forwarded-User"] = "gatus-spoof"
		want["X-Auth-Request-User"] = "gatus-spoof"
		status, body = http.StatusOK, `{"hostname":"fixture","headers":{}}`
		if echoSpoofedHeaders {
			body = `{"hostname":"fixture","headers":{"Cookie":["forwarded"]}}`
		}
	case "/machine-probes/whoami-health":
		want["Authorization"] = "Bearer gatus-invalid"
	default:
		w.WriteHeader(http.StatusNotFound)
		return
	}
	for name, value := range want {
		if req.Header.Get(name) != value {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
	}
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

func serveAccessToken(w http.ResponseWriter, req *http.Request) {
	id, secret, ok := req.BasicAuth()
	if req.Method != http.MethodPost || !ok || id != "fixture-client" ||
		secret != "fixture-secret" ||
		req.FormValue("grant_type") != "client_credentials" ||
		req.FormValue("scope") != "authelia.bearer.authz" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	_, _ = io.WriteString(
		w,
		`{"access_token":"fixture-token","expires_in":3600,"token_type":"Bearer"}`,
	)
}
