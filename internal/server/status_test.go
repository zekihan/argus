package server

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zekihan/go-commons/metrics"

	"github.com/zekihan/argus/internal/alert"
	"github.com/zekihan/argus/internal/config"
	"github.com/zekihan/argus/internal/result"
	"github.com/zekihan/argus/internal/status"
	"github.com/zekihan/argus/internal/store"
)

func TestConsumerScopeAndIndependentRevocation(t *testing.T) {
	dir := t.TempDir()
	defaultFile := filepath.Join(dir, "default")
	operatorFile := filepath.Join(dir, "operator")
	operator := strings.Repeat("O", 32)
	rotated := strings.Repeat("R", 32)
	for path, secret := range map[string]string{defaultFile: testToken, operatorFile: operator} {
		if err := os.WriteFile(path, []byte(secret), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfg := config.Default()
	cfg.TokenFile = defaultFile
	cfg.AccessControl = &config.AccessControl{
		Tokens: testTokens(config.OperatorConsumer, operatorFile),
	}
	reg := metrics.New()
	handler := Handler(fakeRoutes{}, cfg.APITokens(), nil, reg)
	assertStatus := func(path, secret string, code int) {
		t.Helper()
		got := get(t, handler, path, secret)
		if got.Code != code || strings.Contains(got.Body.String(), secret) ||
			strings.Contains(got.Body.String(), dir) {
			t.Fatalf("%s: status=%d body=%s", path, got.Code, got.Body)
		}
	}
	assertStatus(ledgerPath, testToken, http.StatusForbidden)
	assertStatus(ledgerPath, operator, http.StatusNotFound)
	for source, replacement := range map[string]string{".rotate": rotated, ".duplicate": testToken} {
		next := operatorFile + source
		if err := os.WriteFile(next, []byte(replacement), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(next, operatorFile); err != nil {
			t.Fatal(err)
		}
		if replacement == rotated {
			assertStatus("/v1/checks", operator, http.StatusUnauthorized)
			assertStatus("/v1/checks", rotated, http.StatusOK)
			assertStatus("/v1/checks", testToken, http.StatusOK)
		} else {
			assertStatus(ledgerPath, testToken, http.StatusServiceUnavailable)
		}
	}
	if err := os.Remove(operatorFile); err != nil {
		t.Fatal(err)
	}
	assertStatus("/v1/checks", testToken, http.StatusOK)
	assertStatus("/v1/checks", rotated, http.StatusUnauthorized)
	body := scrape(t, reg)
	for _, want := range []string{
		`http_requests_total{consumer="default",method="GET",route="/v1/store/ledger",status="403"} 1`,
		`http_requests_total{consumer="operator",method="GET",route="/v1/store/ledger",status="404"} 1`,
		`http_requests_total{consumer="unauthenticated",method="GET",route="/v1/checks",status="401"}`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics missing %s", want)
		}
	}
}

func TestHistoryPaginationCapsAndRetention(t *testing.T) {
	ctx := t.Context()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "argus.db"), false, nil)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	const count = 105
	sample := store.Sample{
		Collection: "longhorn/volumes", Item: "ns/claim",
		EveryAttempt: true, ValidFor: time.Minute, Healthy: true,
	}
	old := sample
	old.StartedAt = now.Add(-8 * 24 * time.Hour)
	old.EndedAt = old.StartedAt.Add(time.Second)
	batch := store.Batch{Samples: []store.Sample{old}}
	for index := range count {
		sample.StartedAt = now.Add(-time.Duration(count-index) * time.Minute)
		sample.EndedAt = sample.StartedAt.Add(time.Second)
		if index == count-1 {
			sample.Timings = result.PhaseTimings{ConnectMS: new(2.5), ResponseMS: new(4.0)}
		}
		batch.Samples = append(batch.Samples, sample)
	}
	if err := db.Record(ctx, batch); err != nil {
		t.Fatal(err)
	}
	engine, err := alert.New(
		ctx,
		alert.Options{
			Collections: []alert.Collection{
				{Route: "longhorn", Items: []string{"volumes/ns/claim"}},
				{Route: sample.Collection, Items: []string{sample.Item}},
			},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	handler := Handler(fakeRoutes{}, testTokens(config.DefaultConsumer, writeToken(t, testToken)),
		status.New(engine, db), nil)
	const path = "/v1/history/longhorn/volumes/ns/claim"
	first := requestHistory(t, handler, path+"?limit=500")
	if first.Collection != sample.Collection || first.Item != sample.Item ||
		len(first.Samples) != 100 || first.NextBefore == "" {
		t.Fatalf("unexpected first page for %v, with %d samples and cursor %q",
			first.ItemKey, len(first.Samples), first.NextBefore)
	}
	assertHistoryTimings(t, first.Samples)
	second := requestHistory(t, handler, path+"?limit=500&before="+first.NextBefore)
	if len(second.Samples) != count-100 || second.NextBefore != "" ||
		!first.Samples[99].EndedAt.After(second.Samples[0].EndedAt) {
		t.Fatalf("unexpected final page: %+v", second)
	}
	assertHistoryErrors(t, handler, db, path)
}

func assertHistoryTimings(t *testing.T, samples []status.Sample) {
	t.Helper()
	timings := samples[0].Timings
	if timings.ConnectMS == nil || *timings.ConnectMS != 2.5 ||
		timings.ResponseMS == nil || *timings.ResponseMS != 4 ||
		samples[1].Timings != (result.PhaseTimings{}) {
		t.Fatalf("unexpected history timings: %+v", samples[:2])
	}
}

func assertHistoryErrors(t *testing.T, handler http.Handler, db *store.Store, path string) {
	t.Helper()
	bad := get(t, handler, path+"?before=injected-error", testToken)
	if bad.Code != http.StatusBadRequest || strings.Contains(bad.Body.String(), "injected-error") {
		t.Fatalf("invalid cursor: %d %s", bad.Code, bad.Body)
	}
	if err := db.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	closed := get(t, handler, path, testToken)
	if closed.Code != http.StatusServiceUnavailable ||
		closed.Body.String() != "{\"reason\":\"history_unavailable\"}\n" {
		t.Fatalf("closed store: %d %s", closed.Code, closed.Body)
	}
	summary := get(t, handler, "/v1/summary", testToken)
	if summary.Code != http.StatusOK ||
		!strings.Contains(summary.Body.String(), `"historyAvailable":false`) {
		t.Fatalf("summary with closed store: %d %s", summary.Code, summary.Body)
	}
}

func requestHistory(t *testing.T, handler http.Handler, path string) status.History {
	t.Helper()
	resp := get(t, handler, path, testToken)
	var page status.History
	if err := json.Unmarshal(resp.Body.Bytes(), &page); err != nil || resp.Code != http.StatusOK {
		t.Fatalf("history response: %d %s (%v)", resp.Code, resp.Body, err)
	}
	return page
}

func TestIncidentsReturnSuppressionAndRecentDelivery(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "argus.db"), false, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := db.Close(ctx); err != nil {
			t.Error(err)
		}
	}()
	engine, err := alert.New(ctx, alert.Options{
		Store: db,
		Now:   func() time.Time { return now.Add(-time.Minute) },
		Config: config.Alerting{
			Mode: config.ModeShadow,
			Mute: []config.Mute{
				{Item: "pods/ns/a", Until: now.Add(time.Minute), Reason: "PRIVATE_MUTE"},
			},
		},
		Collections: []alert.Collection{
			{
				Route:    "pods",
				MaxAge:   time.Minute,
				Interval: time.Minute,
				Items:    []string{"ns/a"},
				Unit:     config.UnitItem,
				Policy: config.Policy{
					Failure: config.FailurePolicy{Notify: config.NotifyPage, MinFailures: 1},
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	engine.Observe(ctx, store.Batch{Samples: []store.Sample{{
		Collection: "pods", Item: "ns/a", StartedAt: now.Add(-time.Second), EndedAt: now,
		Failures: map[string]string{"ready": "not_ready"},
	}}})
	engine.Tick(ctx, now)
	seedRecentIncident(t, db, now)
	handler := Handler(fakeRoutes{}, testTokens(config.DefaultConsumer, writeToken(t, testToken)),
		status.New(engine, db), nil)
	response := get(t, handler, "/v1/incidents", testToken)
	var payload status.Incidents
	if err := json.Unmarshal(
		response.Body.Bytes(),
		&payload,
	); err != nil || response.Code != http.StatusOK ||
		len(payload.Open) != 1 ||
		len(payload.Recent) != 1 {
		t.Fatalf("incidents response: %d %s (%v)", response.Code, response.Body, err)
	}
	if payload.Open[0].Suppression.MuteSince.IsZero() || payload.Recent[0].ID != 42 ||
		!payload.Recent[0].Real.Done || !payload.HistoryAvailable {
		t.Fatalf("incident state: %+v", payload)
	}
	for _, leak := range []string{"PRIVATE_MUTE", "PRIVATE_NOTIFICATION_BODY", `"windows"`} {
		if strings.Contains(response.Body.String(), leak) {
			t.Errorf("incident response includes %q", leak)
		}
	}
}

func seedRecentIncident(t *testing.T, db *store.Store, now time.Time) {
	t.Helper()
	subject := alert.Key{Collection: "pods", Item: "ns/previous"}
	i := alert.Incident{
		ID: 42, Key: subject, State: "closed", Mode: config.ModeOn, Reason: "healthy",
		Started: now.Add(-2 * time.Hour), Closed: now.Add(-time.Hour),
		Real: alert.Delivery{At: now.Add(-time.Hour), Done: true},
	}
	document, err := json.Marshal(i)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.WriteAlerts(t.Context(), store.AlertWrite{
		Incidents: []store.Incident{
			{
				ID:         i.ID,
				Collection: i.Collection,
				Item:       i.Item,
				ClosedAt:   i.Closed,
				Document:   document,
			},
		},
		Notifications: []store.Notification{{
			At: i.Closed, Kind: "resolved", Outcome: "accepted",
			Text: "PRIVATE_NOTIFICATION_BODY", IncidentIDs: []int64{i.ID},
		}},
	}); err != nil {
		t.Fatal(err)
	}
}
