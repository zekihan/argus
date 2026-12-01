package ui

import (
	"context"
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
	path := linkHref(t, home.Body.String(), key.Collection+"/"+key.Item)
	itemPage := request(t, handler, path)
	if itemPage.Code != http.StatusOK ||
		!strings.Contains(
			itemPage.Body.String(),
			"no_backup",
		) || strings.Contains(itemPage.Body.String(), hostile) {
		t.Fatalf("item page: %d %s", itemPage.Code, itemPage.Body)
	}
	assertHistoryLinks(t, handler, home.Body.String())
	const date = "2006-01-02 15:04:05Z"
	assertPaginationLink(t, handler, path+"?limit=1", "Older samples",
		now.Format(date), now.Add(-10*time.Second).Format(date))
	assertPaginationLink(t, handler, "/?limit=1", "Older notifications",
		"<td>resolved</td>", "<td>firing</td>")
	incident := request(t, handler, "/?incident=42")
	if incident.Code != 200 || !strings.Contains(incident.Body.String(), "Incident #42") ||
		!strings.Contains(
			incident.Body.String(),
			"closed",
		) || strings.Contains(incident.Body.String(), hostile) {
		t.Fatalf("incident page: %d %s", incident.Code, incident.Body)
	}
}

func linkHref(t *testing.T, body, label string) string {
	t.Helper()
	link := regexp.MustCompile(
		`href="([^"]+)">` + regexp.QuoteMeta(html.EscapeString(label)) + `</a>`,
	)
	match := link.FindStringSubmatch(body)
	if len(match) == 0 {
		t.Fatalf("no link for %q", label)
	}
	return html.UnescapeString(match[1])
}

func assertHistoryLinks(t *testing.T, handler Handler, body string) {
	t.Helper()
	if strings.Contains(strings.ToLower(body), "%2f") {
		t.Error("status page contains an encoded slash")
	}
	if path := linkHref(t, body, "gate"); path != "/items/gate" ||
		request(t, handler, path).Code != http.StatusOK {
		t.Errorf("singleton history link failed: %q", path)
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
	if first.Code != http.StatusOK || !strings.Contains(first.Body.String(), newest) ||
		strings.Contains(first.Body.String(), older) {
		t.Fatalf("first page %q: %d %s", path, first.Code, first.Body)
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
	if second.Code != http.StatusOK || !strings.Contains(second.Body.String(), older) ||
		strings.Contains(
			second.Body.String(),
			newest,
		) || strings.Contains(second.Body.String(), label) {
		t.Fatalf("second page %q: %d %s", next, second.Code, second.Body)
	}
}

func assertStatusPage(t *testing.T, got *httptest.ResponseRecorder, key store.ItemKey) {
	t.Helper()
	const hostile = `<script>alert(1)</script>`
	body := got.Body.String()
	for _, want := range []string{
		`http-equiv="refresh" content="60"`, "Open incidents", "Suppressions and maintenance",
		"planned", "blocked by gate", "muted", "no_backup", "0.00%", "0.00 ms", "&lt;script&gt;",
		`href="/items/` + status.ItemPath(key) + `"`, `href="/?incident=42"`,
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
		Notifications: []store.Notification{
			{
				At:          now,
				Kind:        "resolved",
				Outcome:     "shadow",
				Text:        "PRIVATE_NOTIFICATION_BODY",
				IncidentIDs: []int64{i.ID},
			},
			{
				At:      now.Add(-time.Minute),
				Kind:    "firing",
				Outcome: "shadow",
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
