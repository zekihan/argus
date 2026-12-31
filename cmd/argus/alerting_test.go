package main

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zekihan/go-commons/metrics"

	"github.com/zekihan/argus/internal/alert"
	"github.com/zekihan/argus/internal/config"
	"github.com/zekihan/argus/internal/server"
	"github.com/zekihan/argus/internal/store"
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

func TestChecksReportsBuiltInGateModes(t *testing.T) {
	const token = "checks-api-token-for-local-testing"
	dir := t.TempDir()
	group := filepath.Join(dir, "probes-local.json")
	configFile := filepath.Join(dir, "config.json")
	tokenFile := filepath.Join(dir, "token")
	for path, content := range map[string]string{
		group: `{"name":"local","items":[{"name":"tcp","kind":"tcp","address":"127.0.0.1:80"}]}`,
		configFile: fmt.Sprintf(`{"alerting":{"mode":"on","modes":{"apiserver":"shadow","internet":"off","argus":"off"}},
			"probes":{"groupFiles":[%q]},"tokenFile":%q}`, group, tokenFile),
		tokenFile: token,
	} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := config.Load(configFile)
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.DiscardHandler)
	r, err := buildRunner(cfg, nil, logger, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := buildAlerting(t.Context(), cfg, r, nil, true, logger, nil); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/checks", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	response := httptest.NewRecorder()
	server.Handler(r, cfg.APITokens(), nil, nil).ServeHTTP(response, req)
	var body struct {
		Values struct {
			Modes map[string]string `json:"alertingModes"`
		} `json:"values"`
	}
	want := map[string]string{
		config.APIServerGate: config.ModeShadow, config.InternetGate: config.ModeOff,
		alert.SelfTestCollection: config.ModeOn, "probes/local": config.ModeOn,
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(body.Values.Modes, want) {
		t.Fatalf("alertingModes = %v, want %v", body.Values.Modes, want)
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

func TestItemHealthMetricsFollowTheCurrentInventory(t *testing.T) {
	now := time.Now()
	reg := metrics.New()
	e, err := alert.New(t.Context(), alert.Options{
		Config: config.Alerting{Mode: config.ModeOn},
		Collections: []alert.Collection{
			{
				Route:    "group",
				Unit:     config.UnitCollection,
				Interval: time.Minute,
				MaxAge:   3 * time.Minute,
			},
			{
				Route:    "single",
				Unit:     config.UnitCollection,
				Interval: time.Minute,
				MaxAge:   3 * time.Minute,
			},
		},
		Metrics: reg, Now: func() time.Time { return now },
		Logger: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	handler := (&alertRuntime{engine: e}).metricsHandler(
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			reg.WritePrometheus(w)
		}),
	)
	scrape := func() string {
		resp := httptest.NewRecorder()
		handler.ServeHTTP(
			resp,
			httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", nil),
		)
		return resp.Body.String()
	}
	observe := func(dimension string) {
		summary := store.Sample{
			Collection: "group", Healthy: true, StartedAt: now, EndedAt: now,
			Dimensions: map[string]string{"inventory": "ok"},
		}
		single := store.Sample{Collection: "single", Healthy: true, StartedAt: now, EndedAt: now}
		batch := store.Batch{
			Samples: []store.Sample{single}, Summaries: []store.Sample{summary},
			Inventory: map[string][]string{"group": {}},
		}
		if dimension != "" {
			batch.Inventory["group"] = []string{"one"}
			batch.Samples = append(batch.Samples, store.Sample{
				Collection: "group", Item: "one", Healthy: true, StartedAt: now, EndedAt: now,
				Dimensions: map[string]string{dimension: "ok"},
			})
		}
		e.Observe(t.Context(), batch)
	}
	const item = `argus_item_healthy{collection="group",item="one"} `
	const ready = `argus_dimension_healthy{collection="group",dimension="ready",item="one"} `
	const singleton = `argus_item_healthy{collection="single",item=""} `
	const count = `argus_item_samples_total{collection="group",healthy="true",item="one"} `
	observe("ready")
	if body := scrape(); !strings.Contains(body, item+"1") ||
		!strings.Contains(body, singleton+"1") ||
		!strings.Contains(body, ready+"1") {
		t.Fatal(body)
	}
	now = now.Add(4 * time.Minute)
	if body := scrape(); !strings.Contains(body, item+"0") || !strings.Contains(body, ready+"0") {
		t.Errorf("expired gauges before the next tick: %s", body)
	}
	e.Tick(t.Context(), now)
	now = now.Add(time.Minute)
	observe("available")
	if body := scrape(); !strings.Contains(body, item+"1") || strings.Contains(body, ready) ||
		strings.Contains(body, `collection="group",item=""`) {
		t.Errorf("gauges after recovery: %s", body)
	}
	now = now.Add(time.Minute)
	observe("")
	if body := scrape(); strings.Contains(body, item) ||
		strings.Contains(
			body,
			`argus_dimension_healthy{collection="group"`,
		) || !strings.Contains(body, count+"2") {
		t.Errorf("gauges and counters after retirement: %s", body)
	}
}
