//go:build integration

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestStatusListenersStayIsolated(t *testing.T) {
	dir := t.TempDir()
	address, uiAddress, publicAddress := freeAddress(t), freeAddress(t), freeAddress(t)
	tokenFile := filepath.Join(dir, "token")
	write(t, tokenFile, []byte(monitoringToken))
	data, err := json.Marshal(map[string]any{
		"listenAddress": address, "uiAddress": uiAddress, "publicAddress": publicAddress,
		"metricsAddress": "", "tokenFile": tokenFile,
		"store":    map[string]string{"path": filepath.Join(dir, "argus.db")},
		"alerting": map[string]string{"mode": "shadow"},
	})
	if err != nil {
		t.Fatal(err)
	}
	configFile := filepath.Join(dir, "config.json")
	write(t, configFile, data)
	var logs bytes.Buffer
	cmd := exec.CommandContext( //nolint:gosec // Test binary and fixture argv.
		t.Context(),
		binary(t),
		"serve",
		"-config",
		configFile,
	)
	cmd.Stderr = &logs
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })

	client := &http.Client{Timeout: time.Second}
	for _, test := range []struct {
		address, path, token, body string
		code                       int
	}{
		{uiAddress, "/", "", "Argus status", 200},
		{uiAddress, "/healthz", "", `"healthy":true`, 200},
		{uiAddress, "/health", "", `"healthy":true`, 200},
		{uiAddress, "/v1/summary", monitoringToken, "", 404},
		{publicAddress, "/watchdog", "", `{"status":"down"}`, 503},
		{publicAddress, "/healthz", "", "", 404},
		{publicAddress, "/v1/summary", monitoringToken, "", 404},
		{address, "/v1/summary", "", "", 401},
		{address, "/v1/summary", monitoringToken, `"items":[]`, 200},
		{address, "/v1/incidents", monitoringToken, `"open":[]`, 200},
		{address, "/v1/store/ledger", monitoringToken, "", 403},
		{address, "/watchdog", monitoringToken, "", 404},
	} {
		url := "http://" + test.address + test.path
		response := waitListener(t, client, url, test.token)
		body, err := io.ReadAll(response.Body)
		closeErr := response.Body.Close()
		if err != nil || closeErr != nil || response.StatusCode != test.code ||
			!strings.Contains(
				string(body),
				test.body,
			) || strings.Contains(string(body), monitoringToken) ||
			response.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf(
				"%s: %d %s %v (%v / %v)",
				url,
				response.StatusCode,
				body,
				response.Header,
				err,
				closeErr,
			)
		}
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("unclean shutdown: %v, %s", err, logs.String())
		}
	case <-time.After(20 * time.Second):
		t.Fatal("shutdown hung")
	}
}

func waitListener(t *testing.T, client *http.Client, url, token string) *http.Response {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	retry := time.NewTicker(20 * time.Millisecond)
	defer retry.Stop()
	for ctx.Err() == nil {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
		if err != nil {
			t.Fatal(err)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := client.Do(req)
		if err == nil {
			return resp
		}
		select {
		case <-ctx.Done():
		case <-retry.C:
		}
	}
	t.Fatalf("listener never became reachable: %s", url)
	return nil
}
