package status

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zekihan/argus/internal/alert"
	"github.com/zekihan/argus/internal/store"
)

func TestItemPathEscapesSegments(t *testing.T) {
	const collection = "longhorn/volumes"
	for item, want := range map[string]string{
		"":                collection,
		"-":               collection + "/-",
		"ns/a b":          collection + "/ns/a%20b",
		"ns/a.b":          collection + "/ns/a.b",
		"ns/../a":         "",
		"ns/./a":          "",
		"ns//a":           "",
		"ns/a/":           "",
		"ns/%2e":          "",
		"ns/a?b":          "",
		"ns/a#b":          "",
		"ns/a;b":          "",
		"ns/a\\b":         "",
		"ns/a\x00\nb\x7f": "",
	} {
		got := ItemPath(store.ItemKey{Collection: collection, Item: item})
		if got != want || strings.Contains(strings.ToLower(got), "%2f") {
			t.Errorf("ItemPath(%q) = %q, want %q", item, got, want)
		}
	}
}

func openDB(t *testing.T) *store.Store {
	t.Helper()
	db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "status.db"), false, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(context.WithoutCancel(t.Context())); err != nil {
			t.Error(err)
		}
	})
	return db
}

func TestSummaryCacheAndHourBoundary(t *testing.T) {
	db := openDB(t)
	hour := time.Date(2026, time.November, 30, 12, 0, 0, 0, time.UTC)
	now := hour.Add(time.Minute)
	e, err := alert.New(t.Context(), alert.Options{
		Now: func() time.Time { return hour.Add(-time.Hour) },
		Collections: []alert.Collection{
			{Route: "pods", Items: []string{"ns/a"}, MaxAge: time.Minute},
			{Route: "singleton", Items: []string{""}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	source := New(e, db)
	initial := source.Snapshot(t.Context(), now)
	if len(initial.Items) != 2 || !initial.HistoryAvailable ||
		initial.Items[0].ObservedSeconds != 0 ||
		initial.Items[0].Uptime != nil ||
		initial.Items[0].Healthy {
		t.Fatalf("fresh summary: %+v", initial)
	}

	seedHourBoundary(t, db, e, hour, now)
	cached := source.Snapshot(t.Context(), now.Add(cacheTTL-time.Nanosecond))
	if cached.AsOf != initial.AsOf || cached.Items[0].Failures24h != 0 {
		t.Fatalf("summary changed within cache window: %+v", cached)
	}
	assertHourBoundary(t, source.Snapshot(t.Context(), now.Add(cacheTTL)), hour, now)
	stale := source.Snapshot(t.Context(), now.Add(2*time.Minute)).Items[0]
	if stale.Failures[0].Reason != "stale" || !stale.Failures[0].Since.Equal(now.Add(time.Minute)) {
		t.Fatalf("stale item: %+v", stale)
	}
}

func seedHourBoundary(t *testing.T, db *store.Store, e *alert.Engine, hour, now time.Time) {
	t.Helper()
	// The 24h count starts at hour-23h, regardless of the current minute.
	// Same-hour samples include observed time under the previous result.
	for _, at := range []time.Time{
		hour.Add(-23*time.Hour - time.Nanosecond), hour.Add(-23 * time.Hour),
		hour.Add(-time.Nanosecond), hour, now,
	} {
		sample := store.Sample{
			Collection: "pods", Item: "ns/a", StartedAt: at.Add(-time.Second), EndedAt: at,
			ValidFor: time.Minute, Failures: map[string]string{"ready": "not_ready"},
			Latency: new(25 * time.Millisecond),
		}
		batch := store.Batch{
			Samples: []store.Sample{sample},
			Summaries: []store.Sample{
				{Collection: "pods", StartedAt: sample.StartedAt, EndedAt: at, Healthy: true},
			},
		}
		e.Observe(t.Context(), batch)
		if err := db.Record(t.Context(), batch); err != nil {
			t.Fatal(err)
		}
	}
}

func assertHourBoundary(t *testing.T, result Snapshot, hour, now time.Time) {
	t.Helper()
	item := result.Items[0]
	if !result.HistoryAvailable || item.Failures24h != 4 || item.ObservedSeconds < 120 ||
		item.Uptime == nil || *item.Uptime != 0 || item.LastFailureAt == nil ||
		!item.LastFailureAt.Equal(now) || item.LastLatencyMS == nil || *item.LastLatencyMS != 25 {
		t.Fatalf("summary at boundary: %+v", item)
	}
	if item.Item != "ns/a" || result.Items[1].Collection != "singleton" ||
		len(item.Failures) != 1 || !item.Failures[0].Since.Equal(hour.Add(-time.Nanosecond)) {
		t.Fatalf("unexpected current items: %+v", result.Items)
	}
}

func TestSummaryCapsInventory(t *testing.T) {
	items := make([]string, maxItems+1)
	for i := range items {
		items[i] = fmt.Sprintf("item-%05d", i)
	}
	engine, err := alert.New(t.Context(), alert.Options{
		Logger:      slog.New(slog.DiscardHandler),
		Collections: []alert.Collection{{Route: "pods", Items: items}},
	})
	if err != nil {
		t.Fatal(err)
	}
	got := New(engine, nil).Snapshot(t.Context(), time.Now())
	if len(got.Items) != maxItems || !got.Truncated || got.HistoryAvailable ||
		got.Items[0].Item != items[0] ||
		got.Items[maxItems-1].Item != items[maxItems-1] {
		t.Fatalf(
			"invalid summary bound: %d items, truncated=%v, history=%v",
			len(got.Items),
			got.Truncated,
			got.HistoryAvailable,
		)
	}
}
