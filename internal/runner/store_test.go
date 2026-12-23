package runner

import (
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/zekihan/argus/internal/result"
	"github.com/zekihan/argus/internal/store"
)

func TestPersistedFirstSeenRestarts(t *testing.T) {
	last := time.Date(2026, time.December, 1, 10, 0, 0, 0, time.UTC)
	original := last.Add(-8 * 24 * time.Hour)
	for _, tc := range []struct {
		name          string
		gap, interval time.Duration
		first         string
		resumes       bool
	}{
		{"short", 10 * time.Minute, time.Minute, "cordoned", true},
		{"long", 11 * time.Minute, time.Minute, "cordoned", false},
		{"slow check", 12 * time.Minute, 6 * time.Minute, "cordoned", true},
		{"different condition", time.Minute, time.Minute, "skewed", false},
		{"no active condition", time.Minute, time.Minute, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "argus.db")
			db := runnerStore(t, path)
			if err := db.Record(t.Context(), store.Batch{Producer: "fake", Timers: &store.Timers{
				Check: "fake", ObservedAt: last, Since: map[string]time.Time{"cordoned": original},
			}}); err != nil {
				t.Fatal(err)
			}
			closeRunnerStore(t, db)
			db = runnerStore(t, path)
			defer closeRunnerStore(t, db)
			r := New(slog.New(slog.DiscardHandler), "test", nil, time.Minute)
			r.SetStore(db)
			seen := NewFirstSeen()
			e := &entry{check: &fakeCheck{}, firstSeen: seen, timing: Timing{Interval: tc.interval}}
			now := last.Add(tc.gap)
			attempt := r.prepareTimers(t.Context(), e)
			seen.Begin(now)
			var held time.Duration
			if tc.first != "" {
				held = seen.Active(tc.first, true, now)
			}
			if seen.Observed(now) != 0 {
				t.Fatal("resumed timer changed this process's observed time")
			}
			seen.End()
			saved := attempt.finish(true)
			if tc.resumes {
				if held != now.Sub(original) || !saved.Since["cordoned"].Equal(original) {
					t.Fatal(held, saved)
				}
			} else if held != 0 || !saved.Since["cordoned"].IsZero() && tc.first != "cordoned" {
				t.Fatal("an inactive or mismatched condition was retained", held, saved)
			}
			// A cleared timer cannot be resurrected by the second observation.
			if tc.first != "cordoned" {
				seen.Begin(now.Add(time.Minute))
				if elapsed := seen.Active("cordoned", true, now.Add(time.Minute)); elapsed != 0 {
					t.Fatal("inactive condition resumed at its second sample", elapsed)
				}
				seen.End()
			}
		})
	}
}

func runnerStore(t *testing.T, path string) *store.Store {
	t.Helper()
	db, err := store.Open(t.Context(), path, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func closeRunnerStore(t *testing.T, db *store.Store) {
	t.Helper()
	if err := db.Close(t.Context()); err != nil {
		t.Error(err)
	}
}

func TestRunnerKeepsSamplingAfterStoreWriteFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "argus.db")
	db := runnerStore(t, path)
	defer closeRunnerStore(t, db)
	external, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer external.Close()
	_, err = external.ExecContext(t.Context(), `CREATE TRIGGER fail_samples BEFORE INSERT ON samples
		BEGIN SELECT RAISE(ABORT, 'do not leak this'); END`,
	)
	if err != nil {
		t.Fatal(err)
	}
	r := New(slog.New(slog.DiscardHandler), "test", nil, time.Minute)
	r.SetStore(db)
	check := &fakeCheck{}
	expected := store.ItemKey{Collection: "things", Item: "ns/expected"}
	timing := Timing{Interval: time.Minute, Timeout: time.Second, MaxAge: time.Minute}
	r.Add(check, timing)
	r.Refresh(t.Context(), check.Name())
	if code, index := r.Index(time.Now()); code != http.StatusServiceUnavailable ||
		index.Results["store"] != store.Unpersisted || index.Results["sample_fresh"] != result.OK {
		t.Fatal(code, index)
	}
	if _, err := external.ExecContext(t.Context(), `DROP TRIGGER fail_samples`); err != nil {
		t.Fatal(err)
	}
	check.collections = []result.Collection{{
		Route: expected.Collection, Items: []result.Item{
			{Target: expected.Item, Results: map[string]string{"ready": result.OK}},
			{Target: "ns/discovered", Results: map[string]string{"ready": result.OK}},
		},
	}, {Route: "things/system", Singleton: true}}
	r.Refresh(t.Context(), check.Name())
	if code, index := r.Index(
		time.Now(),
	); code != http.StatusOK ||
		index.Results["store"] != result.OK {
		t.Fatal(code, index)
	}
	// An API error is still a completed attempt, including for discovered items.
	check.err = errors.New("sensitive response body")
	r.Refresh(t.Context(), check.Name())
	assertHistory(t, db, expected)
	assertHistory(t, db, store.ItemKey{Collection: "things", Item: "ns/discovered"})
}

func TestSamplesOutlastAnotherWriter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "argus.db")
	db := runnerStore(t, path)
	defer closeRunnerStore(t, db)
	external, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer external.Close()
	external.SetMaxOpenConns(1)
	if _, err := external.ExecContext(t.Context(), `BEGIN IMMEDIATE`); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	release := time.AfterFunc(storeBackoff/2, func() {
		_, _ = external.ExecContext(ctx, `ROLLBACK`)
	})
	defer release.Stop()
	r := New(slog.New(slog.DiscardHandler), "test", nil, time.Minute)
	r.SetStore(db)
	now := time.Now()
	r.persistSamples(t.Context(), store.Batch{Producer: "slow-check", Samples: []store.Sample{
		{
			Collection: "things",
			Item:       "a",
			StartedAt:  now,
			EndedAt:    now,
			Healthy:    true,
			ValidFor:   time.Minute,
		},
	}})
	if health := db.Health(); health.LastWrite != result.OK {
		t.Fatal(health)
	}
}

func assertHistory(t *testing.T, db *store.Store, key store.ItemKey) {
	t.Helper()
	history, err := db.History(t.Context(), key, nil, 10)
	if err != nil || len(history) != 2 || history[0].Failures["collection"] != "collection_error" ||
		history[0].Healthy || !history[1].Healthy {
		t.Fatal(history, err)
	}
}

func TestRunnerHistoryUsesFixedCodesForProbeDetails(t *testing.T) {
	start := time.Now()
	batch := store.Batch{Inventory: map[string][]string{}}
	latency := time.Second
	c := result.Collection{Route: "hosts", Items: []result.Item{{
		Target: "host", Results: map[string]string{"disk": "rawtoken", "ssh": "timeout"},
		DetailDimensions: []string{"disk"}, Latency: &latency,
	}}}
	attempt := store.Sample{StartedAt: start, EndedAt: start.Add(latency)}
	appendSamples(&batch, attempt, c, c, result.OK)
	if len(batch.Samples) != 1 || batch.Samples[0].Healthy ||
		batch.Samples[0].Failures["disk"] != "probe_failed" ||
		batch.Samples[0].Failures["ssh"] != "timeout" || *batch.Samples[0].Latency != latency {
		t.Fatal(batch.Samples)
	}
}
