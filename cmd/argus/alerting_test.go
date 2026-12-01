package main

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/zekihan/go-commons/metrics"

	"github.com/zekihan/argus/internal/alert"
	"github.com/zekihan/argus/internal/config"
)

func TestAlertCollectionsRequiresRegisteredCheckSettings(t *testing.T) {
	cfg, err := config.Parse([]byte(`{"checks":{"upstreams":{"enabled":true,
		"catalog":[{"repository":"owner/repo","host":"codeberg.org"}]}}}`))
	if err != nil {
		t.Fatal(err)
	}
	r, err := buildRunner(cfg, nil, slog.New(slog.DiscardHandler), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := alertCollections(config.Config{}, r, config.Alerting{}, false); err == nil {
		t.Fatal("missing check settings accepted")
	}
}

func TestSelfTestMetricExpiresBetweenTicks(t *testing.T) {
	now := time.Now()
	e, err := alert.New(t.Context(), alert.Options{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	serve := (&alertRuntime{engine: e}).metricsHandler(metrics.New().Handler())
	scrape := func(want string) {
		t.Helper()
		response := httptest.NewRecorder()
		serve.ServeHTTP(
			response,
			httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", nil),
		)
		if !strings.Contains(response.Body.String(), "argus_selftest_ok "+want+"\n") {
			t.Fatalf("expected self-test metric %s", want)
		}
	}
	scrape("1")
	now = now.Add(time.Hour)
	scrape("0")
}
