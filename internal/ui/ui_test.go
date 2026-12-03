package ui

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/zekihan/argus/internal/alert"
	"github.com/zekihan/argus/internal/config"
	"github.com/zekihan/argus/internal/status"
	"github.com/zekihan/argus/internal/store"
)

func request(t *testing.T, handler http.Handler, path string) *httptest.ResponseRecorder {
	t.Helper()
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(
		recorder,
		httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil),
	)
	return recorder
}

func TestWatchdogOnlyServesPublicVerdict(t *testing.T) {
	for up, code := range map[bool]int{false: http.StatusServiceUnavailable, true: http.StatusOK} {
		handler := Watchdog(func(time.Time) bool { return up })
		recorder := request(t, handler, "/watchdog")
		body := "{\"status\":\"down\"}\n"
		if up {
			body = "{\"status\":\"up\"}\n"
		}
		if recorder.Code != code || recorder.Body.String() != body ||
			recorder.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("watchdog: %d %s %v", recorder.Code, recorder.Body, recorder.Header())
		}
		for _, path := range []string{"/", "/watchdog/", "/healthz", "/health", "/v1/summary", "/items/hosts/a"} {
			recorder := request(t, handler, path)
			if recorder.Code != http.StatusNotFound ||
				recorder.Header().Get("Cache-Control") != "no-store" {
				t.Errorf(
					"unexpected public route %s: %d %v",
					path,
					recorder.Code,
					recorder.Header(),
				)
			}
		}
	}
}

func TestUIHealthAliases(t *testing.T) {
	handler := Handler{}
	for _, path := range []string{"/healthz", "/health"} {
		got := request(t, handler, path)
		if got.Code != http.StatusOK || got.Body.String() != "{\"healthy\":true}\n" {
			t.Errorf("%s: %d %s", path, got.Code, got.Body)
		}
	}
	for _, path := range []string{"/watchdog", "/v1/incidents", "/healthz/", "/items/hosts"} {
		if got := request(t, handler, path); got.Code != http.StatusNotFound {
			t.Errorf("%s: %d", path, got.Code)
		}
	}
}

func TestStatusEscapesNamesAndLinksToHistory(t *testing.T) {
	const hostile = `<script>alert(1)</script>`
	now := time.Now().UTC()
	db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "ui.db"), false, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(context.WithoutCancel(t.Context())); err != nil {
			t.Error(err)
		}
	})
	engine, err := alert.New(t.Context(), alert.Options{
		Now: func() time.Time { return now.Add(-time.Hour) },
		Config: config.Alerting{
			Maintenance: []config.Maintenance{
				{
					Name:     "planned",
					Weekdays: []string{"sun", "mon", "tue", "wed", "thu", "fri", "sat"},
					Start:    "00:00",
					Minutes:  1440,
				},
			},
			Mute: []config.Mute{
				{
					Item:   "longhorn/volumes/*/*",
					Until:  now.Add(time.Hour),
					Reason: "PRIVATE_MUTE_TEXT",
				},
			},
		},
		Collections: []alert.Collection{
			{
				Route: "gate", Gate: "gate", Items: []string{""}, MaxAge: time.Minute,
				Policy: config.Policy{Failure: config.FailurePolicy{Notify: config.NotifyPage}},
			},
			{
				Route: "longhorn/volumes", Scope: "longhorn", Items: []string{hostile},
				DependsOn: []string{"gate"}, MaxAge: time.Minute,
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	key := store.ItemKey{Collection: "longhorn/volumes", Item: hostile}
	sample := store.Sample{
		Collection: key.Collection,
		Item:       key.Item,
		ValidFor:   time.Minute,
		Failures: map[string]string{
			"backup": "no_backup",
		},
		Latency:      new(time.Duration(0)),
		EveryAttempt: true,
	}
	for _, at := range []time.Time{now.Add(-10 * time.Second), now} {
		sample.StartedAt, sample.EndedAt = at.Add(-time.Second), at
		batch := store.Batch{Samples: []store.Sample{
			sample,
			{
				Collection: "gate",
				StartedAt:  sample.StartedAt,
				EndedAt:    at,
				Failures:   map[string]string{"api": "unavailable"},
			},
		}}
		engine.Observe(t.Context(), batch)
		if err := db.Record(t.Context(), batch); err != nil {
			t.Fatal(err)
		}
	}
	addNotificationFixture(t, db, now, key)
	handler := Handler{Source: status.New(engine, db)}
	home := request(t, handler, "/")
	assertStatusPage(t, home, key)
	path := "/items/" + status.ItemPath(key)
	itemPage := visit(t, handler, linkHref(t, home.Body.String(), key.Item))
	if itemPage.Code != http.StatusOK ||
		!strings.Contains(
			itemPage.Body.String(),
			"no_backup",
		) || !strings.Contains(itemPage.Body.String(), "10s observed") ||
		strings.Contains(itemPage.Body.String(), hostile) {
		t.Fatalf("item page: %d %s", itemPage.Code, itemPage.Body)
	}
	assertHistoryLinks(t, handler, home.Body.String())
	assertPaginationLink(t, handler, path+"?limit=1", "Older samples",
		now.Format(time.RFC3339), now.Add(-10*time.Second).Format(time.RFC3339))
	assertPaginationLink(t, handler, "/?limit=1", "Older notifications",
		"</span>Resolved", "</span>Firing")
	assertNotificationReturn(t, handler, key)
	assertStatusFilters(t, handler, key)
	assertLiveSummary(t, handler)
	assertFreshUnhealthyLink(t, handler)
	assertClearedRowFallback(t, handler, key)
	assertStaticItemHistory(t, handler, path)
	incident := request(t, handler, "/?incident=42")
	if incident.Code != 200 || !strings.Contains(incident.Body.String(), "Incident #42") ||
		!strings.Contains(
			incident.Body.String(),
			">Closed</",
		) || strings.Contains(incident.Body.String(), hostile) {
		t.Fatalf("incident page: %d %s", incident.Code, incident.Body)
	}
}

func linkHref(t *testing.T, body, label string) string {
	t.Helper()
	link := regexp.MustCompile(
		`href="([^"]+)"[^>]*>` + regexp.QuoteMeta(html.EscapeString(label)) + `</a>`,
	)
	match := link.FindStringSubmatch(body)
	if len(match) == 0 {
		t.Fatalf("no link for %q", label)
	}
	return html.UnescapeString(match[1])
}

func visit(t *testing.T, handler Handler, href string) *httptest.ResponseRecorder {
	t.Helper()
	target, err := url.Parse(href)
	if err != nil {
		t.Fatal(err)
	}
	return request(t, handler, target.RequestURI())
}

func assertHistoryLinks(t *testing.T, handler Handler, body string) {
	t.Helper()
	for _, match := range regexp.MustCompile(`href="(/items/[^"?]+)`).FindAllStringSubmatch(body, -1) {
		if strings.Contains(strings.ToLower(match[1]), "%2f") {
			t.Errorf("item path contains an encoded slash: %q", match[1])
		}
	}
	if path := linkHref(t, body, "gate"); !strings.HasPrefix(path, "/items/gate?from=") ||
		visit(t, handler, path).Code != http.StatusOK {
		t.Errorf("singleton history link failed: %q", path)
	}
	singleton := request(t, handler, "/?incident=43")
	href := linkHref(t, singleton.Body.String(), "Sample history")
	if !strings.HasPrefix(href, "/items/gate") || visit(t, handler, href).Code != http.StatusOK {
		t.Error("singleton incident did not link to its sample history")
	}
	for _, path := range []string{
		"/items/unknown/a", "/items/longhorn/volumes", "/items/longhorn/volumes/missing",
		"/items/gate/.", "/items/gate/%2e%2E", "/items/gate//x", "/items/gate/",
		"/items/longhorn%2Fvolumes/missing",
	} {
		if got := request(t, handler, path); got.Code != http.StatusNotFound {
			t.Errorf("%s: got %d, want 404", path, got.Code)
		}
	}
}

func assertPaginationLink(t *testing.T, handler Handler, path, label, newest, older string) {
	t.Helper()
	first := request(t, handler, path)
	_, firstRecords, _ := strings.Cut(first.Body.String(), `class="record-list"`)
	if first.Code != http.StatusOK || !strings.Contains(firstRecords, newest) ||
		strings.Contains(firstRecords, older) {
		t.Fatalf("first page %q returned status %d or an unexpected record", path, first.Code)
	}
	base, err := url.Parse(path)
	if err != nil {
		t.Fatal(err)
	}
	href := linkHref(t, first.Body.String(), label)
	next, err := base.Parse(href)
	if err != nil {
		t.Fatal(err)
	}
	second := request(t, handler, next.RequestURI())
	_, secondRecords, _ := strings.Cut(second.Body.String(), `class="record-list"`)
	if second.Code != http.StatusOK || !strings.Contains(secondRecords, older) ||
		strings.Contains(secondRecords, newest) || strings.Contains(second.Body.String(), label) {
		t.Fatalf("second page %q returned status %d or an unexpected record", next, second.Code)
	}
}

func assertStatusPage(t *testing.T, got *httptest.ResponseRecorder, key store.ItemKey) {
	t.Helper()
	const hostile = `<script>alert(1)</script>`
	body := got.Body.String()
	for _, want := range []string{
		"Enable live summary", "Open incidents", "Suppressions and maintenance",
		"planned", "Blocked by gate", "Muted", "no_backup", "0.00%", "0.00 ms", "&lt;script&gt;",
		"Daily intervals (UTC)", "Had failures", "No data", "Snapshot taken", "10s observed",
		`href="/items/` + status.ItemPath(key) + `?from=`, `incident=42`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q from response %d", want, got.Code)
		}
	}
	for _, leak := range []string{hostile, "old_notice", "<script", "javascript:", "PRIVATE_MUTE_TEXT", "PRIVATE_NOTIFICATION_BODY"} {
		if strings.Contains(body, leak) {
			t.Errorf("unexpected %q in status page", leak)
		}
	}
	if got.Code != http.StatusOK ||
		!strings.Contains(got.Header().Get("Content-Security-Policy"), "default-src 'none'") {
		t.Fatalf("status page: %d %v %s", got.Code, got.Header(), body)
	}
}

const (
	refreshMeta = `http-equiv="refresh"`
	liveHealth  = `id="live-health"`
)

func assertStatusFilters(t *testing.T, handler Handler, key store.ItemKey) {
	t.Helper()
	target := "/?q=LONGHORN&verdict=unhealthy"
	filtered := request(t, handler, target)
	body := filtered.Body.String()
	if filtered.Code != http.StatusOK || !strings.Contains(body, "Showing 1 of 2 items") ||
		!strings.Contains(body, "Enable live summary") ||
		strings.Contains(body, refreshMeta) {
		t.Fatalf("filtered view: %d %s", filtered.Code, body)
	}
	live := visit(t, handler, linkHref(t, body, "Enable live summary"))
	if live.Code != http.StatusOK || !strings.Contains(live.Body.String(), liveHealth) ||
		!strings.Contains(live.Body.String(), "Showing 1 of 2 items") {
		t.Errorf("enabling auto-refresh did not preserve the filters: %d", live.Code)
	}
	paused := visit(t, handler, linkHref(t, live.Body.String(), "Pause live summary"))
	if paused.Code != http.StatusOK || strings.Contains(paused.Body.String(), liveHealth) {
		t.Errorf("pause did not disable auto-refresh: %d", paused.Code)
	}
	fromFilter := visit(t, handler, linkHref(t, live.Body.String(), key.Item))
	focus := rowID(key, "check")
	returnURL := linkHref(t, fromFilter.Body.String(), "Back to monitored items")
	if fromFilter.Code != http.StatusOK ||
		returnURL != "/?q=LONGHORN&refresh=on&verdict=unhealthy&focus="+focus+"#"+focus {
		t.Error("item history lost the originating row, filters, or live setting")
	}
	returned := visit(t, handler, returnURL)
	if !strings.Contains(returned.Body.String(), `<details class="history" open>`) {
		t.Error("returning to an item did not open its daily breakdown")
	}
	const refreshBase = "/?q=LONGHORN&refresh=on&reload=1&verdict=unhealthy&focus="
	refresh := linkHref(t, returned.Body.String(), "Refresh details")
	if refresh != refreshBase+focus+"#"+focus {
		t.Errorf("refreshing the returned row lost its location or filters: %s", refresh)
	}
}

func assertClearedRowFallback(t *testing.T, handler Handler, key store.ItemKey) {
	t.Helper()
	focus := rowID(key, "check")
	missing := request(t, handler, "/?refresh=on&verdict=healthy&focus="+focus)
	const target = "/?refresh=on&verdict=healthy&focus=monitored#monitored"
	if missing.Code != http.StatusSeeOther || missing.Header().Get("Location") != target {
		t.Fatalf("missing row redirected to %q, got status %d",
			missing.Header().Get("Location"), missing.Code)
	}
	filtered := visit(t, handler, target)
	if !strings.Contains(filtered.Body.String(), "No monitored items match these filters.") {
		t.Error("missing row fallback did not show the empty filtered list")
	}
}

func assertStaticItemHistory(t *testing.T, handler Handler, itemPath string) {
	t.Helper()
	detail := request(t, handler, itemPath+"?limit=1&refresh=on")
	if strings.Contains(detail.Body.String(), refreshMeta) {
		t.Error("item history refreshes automatically")
	}
	href, err := url.Parse(linkHref(t, detail.Body.String(), "Older samples"))
	if err != nil {
		t.Fatal(err)
	}
	older := request(t, handler, href.RequestURI())
	if older.Code != http.StatusOK || !strings.Contains(older.Body.String(), "Latest samples") {
		t.Errorf("older samples lost pagination: %d", older.Code)
	}
}

func assertLiveSummary(t *testing.T, handler Handler) {
	t.Helper()
	live := request(t, handler, "/?q=LONGHORN&refresh=on")
	body := live.Body.String()
	policy := live.Header().Get("Content-Security-Policy")
	if strings.Contains(body, refreshMeta) || strings.Contains(body, "<iframe") ||
		!strings.Contains(body, `name="refresh" value="on"`) ||
		!strings.Contains(body, liveHealth) || !strings.Contains(policy, "connect-src 'self'") {
		t.Error("live summary must be available without a second document request")
	}
	_, tail, _ := strings.Cut(body, "<script>")
	script, _, closed := strings.Cut(tail, "</script>")
	sum := sha256.Sum256([]byte(script))
	expected := "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
	if !closed || !strings.Contains(policy, expected) {
		t.Error("the policy hash does not match the inline polling script")
	}
	if strings.Count(body, `id="details-bar"`) != 1 ||
		strings.Count(body, ">Refresh details</a>") != 1 ||
		!strings.Contains(body, `id="retry-connection" type="button" hidden`) ||
		!strings.Contains(body, `<template id="live-overview-end"></template>`) {
		t.Error("the live overview must render one details snapshot and refresh control")
	}
	refresh := linkHref(t, body, "Refresh details")
	if refresh != "/?q=LONGHORN&refresh=on&reload=1#monitored" {
		t.Errorf("the server-side refresh URL lost the filtered view: %s", refresh)
	}
	assertLivePoll(t, handler)
}

func assertLivePoll(t *testing.T, handler Handler) {
	t.Helper()
	summary := readLiveHealth(t, handler)
	if summary.AsOf.IsZero() || summary.Updated != summary.AsOf.Format(utcLayout) ||
		summary.Tone != unhealthyState || summary.Unhealthy != 2 || summary.Healthy != 0 ||
		summary.Pending != 0 || len(summary.Revision) != 64 {
		t.Errorf("invalid live summary: %+v", summary)
	}
}

func readLiveHealth(t *testing.T, handler Handler) liveHealthData {
	t.Helper()
	data := request(t, handler, "/?panel=live-health")
	var summary liveHealthData
	if data.Code != http.StatusOK || data.Header().Get("Content-Type") != "application/json" ||
		json.Unmarshal(data.Body.Bytes(), &summary) != nil {
		t.Fatalf("invalid live summary response: %d %s", data.Code, data.Body)
	}
	return summary
}

func TestLiveSummaryRevisionDetectsVerdictSwap(t *testing.T) {
	const route = "database"
	items := []string{"primary", "replica"}
	now := time.Now().Add(-time.Second)
	engine, err := alert.New(t.Context(), alert.Options{
		Now: func() time.Time { return now.Add(-time.Minute) },
		Collections: []alert.Collection{
			{Route: route, Items: items, MaxAge: time.Minute, Unit: config.UnitItem},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	handler := Handler{Source: status.New(engine, nil)}
	observe := func(at time.Time, failed string) {
		batch := store.Batch{}
		for _, item := range items {
			sample := store.Sample{
				Collection: route, Item: item, StartedAt: at.Add(-time.Second), EndedAt: at,
				Healthy: item != failed,
			}
			if !sample.Healthy {
				sample.Failures = map[string]string{"network": "timeout"}
			}
			batch.Samples = append(batch.Samples, sample)
		}
		engine.Observe(t.Context(), batch)
	}
	observe(now.Add(-2*time.Second), "replica")
	before := readLiveHealth(t, handler)
	page := request(t, handler, "/?refresh=on&verdict=unhealthy")
	if !strings.Contains(page.Body.String(), `data-revision="`+before.Revision+`"`) {
		t.Fatal("live summary and overview disagree on the initial revision")
	}
	observe(now.Add(-time.Second), "primary")
	after := readLiveHealth(t, handler)
	if before.Healthy != 1 || before.Unhealthy != 1 || after.Healthy != before.Healthy ||
		after.Unhealthy != before.Unhealthy || after.Open != before.Open ||
		after.Revision == before.Revision {
		t.Fatalf("unexpected revision after verdict swap: before %+v, after %+v", before, after)
	}
	observe(now, "primary")
	if same := readLiveHealth(t, handler); same.Revision != after.Revision {
		t.Fatal("recording unchanged verdicts changed the revision")
	}
}

func assertFreshUnhealthyLink(t *testing.T, handler Handler) {
	t.Helper()
	const current = "/?refresh=on&verdict=unhealthy#monitored"
	first := visit(t, handler, current)
	next := linkHref(t, first.Body.String(), "View unhealthy items")
	if next != "/?refresh=on&reload=1&verdict=unhealthy#monitored" {
		t.Fatalf("unhealthy shortcut did not force a new request: %q", next)
	}
	second := visit(t, handler, next)
	if linkHref(t, second.Body.String(), "View unhealthy items") !=
		"/?refresh=on&reload=0&verdict=unhealthy#monitored" {
		t.Error("unhealthy shortcut did not rotate the reload parameter")
	}
}

func TestExplicitOverviewRefreshUsesLatestCheck(t *testing.T) {
	const route = "gateway"
	for _, action := range []string{"Refresh details", "View unhealthy items"} {
		t.Run(action, func(t *testing.T) {
			now := time.Now().Add(-2 * time.Second)
			engine, err := alert.New(t.Context(), alert.Options{
				Now: func() time.Time { return now.Add(-time.Minute) },
				Collections: []alert.Collection{
					{Route: route, Items: []string{""}, MaxAge: time.Minute},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			handler := Handler{Source: status.New(engine, nil)}
			sample := store.Sample{
				Collection: route, StartedAt: now.Add(-time.Second), EndedAt: now, Healthy: true,
			}
			engine.Observe(t.Context(), store.Batch{Samples: []store.Sample{sample}})
			initial := request(t, handler, "/?refresh=on")
			href := linkHref(t, initial.Body.String(), action)
			sample.StartedAt, sample.EndedAt = now, now.Add(time.Second)
			sample.Healthy, sample.Failures = false, map[string]string{"network": "timeout"}
			engine.Observe(t.Context(), store.Batch{Samples: []store.Sample{sample}})
			poll := request(t, handler, "/?panel=live-health")
			var summary liveHealthData
			decodeErr := json.Unmarshal(poll.Body.Bytes(), &summary)
			if poll.Code != http.StatusOK || decodeErr != nil || summary.Unhealthy != 1 {
				t.Fatalf("poll reused the cached verdict: %d %s", poll.Code, poll.Body)
			}
			cached := request(t, handler, "/")
			if !strings.Contains(cached.Body.String(), "All monitored items healthy") {
				t.Error("poll replaced the cached overview snapshot")
			}
			page := visit(t, handler, href)
			if page.Code != http.StatusOK ||
				!strings.Contains(page.Body.String(), "Some items are unhealthy") {
				t.Fatalf("overview reused stale verdict after %q, status %d", action, page.Code)
			}
		})
	}
}

func TestItemVerdictUsesLatestSampleWithCachedOverview(t *testing.T) {
	const route = "gateway"
	now := time.Now().UTC().Add(-time.Second)
	ctx := t.Context()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "ui.db"), false, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(context.WithoutCancel(ctx)); err != nil {
			t.Error(err)
		}
	})
	engine, err := alert.New(ctx, alert.Options{
		Now: func() time.Time { return now.Add(-time.Minute) },
		Collections: []alert.Collection{
			{Route: route, Items: []string{""}, MaxAge: time.Minute},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	handler := Handler{Source: status.New(engine, db)}
	sample := store.Sample{
		Collection: route, StartedAt: now.Add(-2 * time.Second), EndedAt: now.Add(-time.Second),
		Healthy: true, ValidFor: time.Minute, EveryAttempt: true,
	}
	for _, healthy := range []bool{true, false} {
		if !healthy {
			sample.StartedAt, sample.EndedAt = sample.EndedAt, now
			sample.Healthy, sample.Failures = false, map[string]string{"network": "timeout"}
		}
		batch := store.Batch{Samples: []store.Sample{sample}}
		engine.Observe(ctx, batch)
		if err := db.Record(ctx, batch); err != nil {
			t.Fatal(err)
		}
		if healthy {
			request(t, handler, "/?refresh=on")
		}
	}
	item := request(t, handler, "/items/"+route)
	_, details, _ := strings.Cut(item.Body.String(), `class="panel item-current"`)
	verdict, records, _ := strings.Cut(details, "</dl>")
	const unhealthyPill = `class="pill unhealthy">Unhealthy`
	stamp := `datetime="` + now.Format(time.RFC3339) + `"`
	if item.Code != http.StatusOK || !strings.Contains(verdict, unhealthyPill) ||
		!strings.Contains(verdict, stamp) || !strings.Contains(records, unhealthyPill) ||
		!strings.Contains(records, stamp) {
		t.Errorf("item status %d, verdict and history disagree: %s", item.Code, verdict)
	}
	cached := request(t, handler, "/")
	if !strings.Contains(cached.Body.String(), "All monitored items healthy") {
		t.Error("opening an item replaced the cached overview snapshot")
	}
}

func assertNotificationReturn(t *testing.T, handler Handler, key store.ItemKey) {
	t.Helper()
	overview := request(t, handler, "/?limit=1")
	href := linkHref(t, overview.Body.String(), "Older notifications")
	older := request(t, handler, strings.TrimSuffix(href, "#notifications"))
	_, notificationLog, _ := strings.Cut(older.Body.String(), `id="notifications"`)
	detail := request(t, handler, linkHref(t, notificationLog, itemName(key)))
	if detail.Code != http.StatusOK ||
		linkHref(t, detail.Body.String(), "Back to notifications") != href {
		t.Error("incident detail lost the originating notification page")
	}
	external := request(t, handler, "/?incident=42&from=https://example.net/%23notifications")
	if linkHref(t, external.Body.String(), "Back to notifications") != "/#notifications" {
		t.Error("incident detail accepted an external return location")
	}
}

func addNotificationFixture(t *testing.T, db *store.Store, now time.Time, key store.ItemKey) {
	t.Helper()
	subject := alert.Key{Collection: key.Collection, Item: key.Item}
	i := alert.Incident{
		ID: 42, Key: subject, State: "closed",
		Mode: config.ModeShadow, Started: now.Add(-time.Minute), Closed: now,
	}
	document, err := json.Marshal(i)
	if err != nil {
		t.Fatal(err)
	}
	singleton := i
	singleton.ID = 43
	singleton.Key = alert.Key{Collection: "gate"}
	singletonDocument, err := json.Marshal(singleton)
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
			{
				ID:         singleton.ID,
				Collection: singleton.Collection,
				ClosedAt:   singleton.Closed,
				Document:   singletonDocument,
			},
		},
		Notifications: []store.Notification{
			{
				At:          now,
				Kind:        "resolved",
				Outcome:     "shadow",
				Text:        "PRIVATE_NOTIFICATION_BODY",
				IncidentIDs: []int64{i.ID},
			},
			{
				At:          now.Add(-time.Minute),
				Kind:        "firing",
				Outcome:     "shadow",
				IncidentIDs: []int64{i.ID},
			},
			{
				At:          now.Add(-8 * 24 * time.Hour),
				Kind:        "old_notice",
				Outcome:     "shadow",
				IncidentIDs: []int64{i.ID},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
}
