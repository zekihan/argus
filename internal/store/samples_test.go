package store

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zekihan/go-commons/metrics"
)

func TestHistoryRollupsAndRetention(t *testing.T) {
	db := openTestStore(t, filepath.Join(t.TempDir(), "argus.db"), false)
	defer closeTestStore(t, db)
	hour := time.Date(2026, time.December, 1, 12, 0, 0, 0, time.UTC)
	key := ItemKey{Collection: "nodes", Item: "one"}
	latency := 200 * time.Millisecond
	sample := Sample{Collection: key.Collection, Item: key.Item, ValidFor: 3 * time.Minute}
	batch := Batch{Producer: "nodes"}
	for _, tick := range []struct {
		offset  time.Duration
		failure string
	}{
		{-time.Minute, ""},
		{time.Minute, ""},
		{2 * time.Minute, "cordoned"},
		{3 * time.Minute, "cordoned"},
		{4 * time.Minute, "skewed"},
		{20 * time.Minute, ""},
	} {
		sample.EndedAt = hour.Add(tick.offset)
		sample.StartedAt = sample.EndedAt.Add(-latency)
		sample.Latency = &latency
		sample.Healthy = tick.failure == ""
		sample.Failures = nil
		if !sample.Healthy {
			sample.Failures = map[string]string{"ready": tick.failure}
		}
		batch.Samples = append(batch.Samples, sample)
	}
	// One check tick may carry many items. The store also accepts a batch of
	// ordered attempts from one producer.
	if err := db.Record(t.Context(), batch); err != nil {
		t.Fatal(err)
	}
	assertHistoryPages(t, db, key, batch.Samples[5].StartedAt, latency)
	assertRollupPages(t, db, key, hour, latency)
	assertLastFailure(t, db, hour.Add(4*time.Minute))
	if err := db.Prune(t.Context(), hour); err != nil {
		t.Fatal(err)
	}
	history, err := db.History(t.Context(), key, nil, MaxPageRows)
	if err != nil || len(history) != 3 {
		t.Fatal(history, err)
	}
	rollups, err := db.Rollups(t.Context(), key, time.Time{}, MaxPageRows)
	if err != nil || len(rollups) != 1 || !rollups[0].Hour.Equal(hour) {
		t.Fatal(rollups, err)
	}
}

func assertHistoryPages(
	t *testing.T,
	db *Store,
	key ItemKey,
	started time.Time,
	latency time.Duration,
) {
	t.Helper()
	history, err := db.History(t.Context(), key, nil, 2)
	if err != nil || len(history) != 2 || !history[0].Healthy ||
		history[1].Failures["ready"] != "skewed" || *history[1].Latency != latency ||
		!history[0].StartedAt.Equal(started) {
		t.Fatal(history, err)
	}
	next, err := db.History(t.Context(), key, &history[1].SampleCursor, 7)
	if err != nil || len(next) != 2 || next[0].Failures["ready"] != "cordoned" || !next[1].Healthy {
		t.Fatal(next, err)
	}
}

func assertRollupPages(
	t *testing.T,
	db *Store,
	key ItemKey,
	hour time.Time,
	latency time.Duration,
) {
	t.Helper()
	rollups, err := db.Rollups(t.Context(), key, time.Time{}, 1)
	if err != nil || len(rollups) != 1 {
		t.Fatal(rollups, err)
	}
	row := rollups[0]
	if !row.Hour.Equal(hour) || !hasCoverage(row, 420, 120, 3) {
		t.Fatal(row)
	}
	if row.LatencyCount != 5 || row.LatencySumNS != float64(5*latency) ||
		*row.LatencyMin != latency || *row.LatencyMax != latency {
		t.Fatal(row)
	}
	older, err := db.Rollups(t.Context(), key, row.Hour, 2)
	if err != nil || len(older) != 1 {
		t.Fatal(older, err)
	}
	if !hasCoverage(older[0], 60, 60, 0) {
		t.Fatal(older, err)
	}
}

func hasCoverage(row Rollup, observed, healthy float64, failures int) bool {
	return row.ObservedSeconds == observed && row.HealthySeconds == healthy &&
		row.FailureCount == failures
}

func assertLastFailure(t *testing.T, db *Store, at time.Time) {
	t.Helper()
	items, err := db.Items(t.Context(), ItemKey{}, 1)
	if err != nil || len(items) != 1 || !items[0].Healthy ||
		!items[0].LastFailureAt.Equal(at) {
		t.Fatal(items, err)
	}
}

func TestProbeRetainsEverySampleAndQueriesAreCapped(t *testing.T) {
	db := openTestStore(t, filepath.Join(t.TempDir(), "argus.db"), false)
	defer closeTestStore(t, db)
	now := time.Now().UTC()
	key := ItemKey{Collection: "probes", Item: "check"}
	batch := Batch{Producer: "probe"}
	for i := range MaxPageRows + 2 {
		at := now.Add(time.Duration(i) * time.Second)
		batch.Samples = append(batch.Samples, Sample{
			Collection: key.Collection, Item: key.Item, StartedAt: at, EndedAt: at, Healthy: true,
			EveryAttempt: true, ValidFor: 3 * time.Second,
		})
	}
	if err := db.Record(t.Context(), batch); err != nil {
		t.Fatal(err)
	}
	first, err := db.History(t.Context(), key, nil, 10*MaxPageRows)
	if err != nil || len(first) != MaxPageRows {
		t.Fatal(len(first), err)
	}
	rest, err := db.History(t.Context(), key, &first[len(first)-1].SampleCursor, 0)
	if err != nil || len(rest) != 2 || !rest[1].EndedAt.Equal(now) {
		t.Fatal(rest, err)
	}
	if err := db.Record(t.Context(), Batch{Producer: "probe", Inventory: map[string][]string{
		key.Collection: {},
	}}); err != nil {
		t.Fatal(err)
	}
	if items, err := db.Items(t.Context(), ItemKey{}, 2); err != nil || len(items) != 0 {
		t.Fatal("removed item stayed current", items, err)
	}
}

func TestFailedBatchRollsBackSamplesAndTimers(t *testing.T) {
	reg := metrics.New()
	db, err := Open(t.Context(), filepath.Join(t.TempDir(), "argus.db"), false, reg)
	if err != nil {
		t.Fatal(err)
	}
	defer closeTestStore(t, db)
	execTestSQL(t, db, `CREATE TRIGGER fail_timer BEFORE INSERT ON timers
		BEGIN SELECT RAISE(ABORT, 'sensitive SQLite text'); END`,
	)
	now := time.Now().UTC()
	sample := Sample{Collection: "nodes", Item: "one", StartedAt: now, EndedAt: now, Healthy: true}
	batch := Batch{
		Producer: "nodes",
		Samples:  []Sample{sample},
		Timers: &Timers{
			Check:      "nodes",
			ObservedAt: now,
			Since:      map[string]time.Time{"cordoned": now},
		},
	}
	if err := db.Record(t.Context(), batch); !errors.Is(err, errWrite) ||
		db.Health().Result() != Unpersisted || strings.Contains(err.Error(), "sensitive") {
		t.Fatal(err, db.Health())
	}
	if items, err := db.Items(t.Context(), ItemKey{}, 5); err != nil || len(items) != 0 {
		t.Fatal("failed batch partially committed", items, err)
	}
	if reg.Counter("argus_store_write_errors_total", nil).Get() != 1 {
		t.Fatal("write error counter was not incremented")
	}
	execTestSQL(t, db, `DROP TRIGGER fail_timer`)
	if err := db.Prune(
		t.Context(),
		now.Add(-time.Hour),
	); err != nil ||
		db.Health().Result() != Unpersisted {
		t.Fatal("an unrelated write masked the failure", err, db.Health())
	}
	if err := db.Record(t.Context(), batch); err != nil || db.Health().Result() != "ok" {
		t.Fatal(err, db.Health())
	}
	assertStoredTimersAndMetrics(t, db, batch.Timers.Check, now, reg)
}

func assertStoredTimersAndMetrics(
	t *testing.T,
	db *Store,
	check string,
	now time.Time,
	reg *metrics.Registry,
) {
	t.Helper()
	timers, err := db.LoadTimers(t.Context(), check)
	if err != nil || !timers.ObservedAt.Equal(now) || !timers.Since["cordoned"].Equal(now) {
		t.Fatal(timers, err)
	}
	db.observeMetrics(t.Context(), reg)
	if reg.Gauge("argus_store_rows", metrics.Labels{"table": "samples"}).Get() != 1 ||
		reg.Gauge("argus_store_size_bytes", nil).Get() <= 0 {
		t.Fatal("store metrics did not report current size and count")
	}
}

func TestRetireCollectionsPreservesOtherOwnersAndHistory(t *testing.T) {
	db := openTestStore(t, filepath.Join(t.TempDir(), "argus.db"), false)
	defer closeTestStore(t, db)
	now := time.Now()
	for _, owner := range []string{"runner", "probe"} {
		sample := Sample{
			Collection: owner,
			Item:       "one",
			StartedAt:  now,
			EndedAt:    now,
			Healthy:    true,
		}
		if err := db.Record(
			t.Context(),
			Batch{Owner: owner, Producer: owner, Samples: []Sample{sample}},
		); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.RetireCollections(t.Context(), "runner", nil); err != nil {
		t.Fatal(err)
	}
	left, err := db.Items(t.Context(), ItemKey{}, 10)
	if err != nil || len(left) != 1 || left[0].Collection != "probe" {
		t.Fatal(left, err)
	}
	history, err := db.History(t.Context(), ItemKey{Collection: "runner", Item: "one"}, nil, 10)
	if err != nil || len(history) != 1 {
		t.Fatal(history, err)
	}
}

func TestPruneKeepsEachItemsLatestSample(t *testing.T) {
	db := openTestStore(t, filepath.Join(t.TempDir(), "argus.db"), false)
	defer closeTestStore(t, db)
	now := time.Date(2026, time.December, 1, 12, 0, 0, 0, time.UTC)
	stable := ItemKey{Collection: "nodes", Item: "stable"}
	changing := ItemKey{Collection: "nodes", Item: "changing"}
	batch := Batch{Producer: "nodes"}
	for _, s := range []struct {
		key     ItemKey
		age     time.Duration
		healthy bool
	}{
		{stable, 10 * 24 * time.Hour, true},
		{changing, 9 * 24 * time.Hour, true},
		{changing, 8 * 24 * time.Hour, false},
		{changing, time.Hour, true},
	} {
		sample := Sample{
			Collection: s.key.Collection, Item: s.key.Item, Healthy: s.healthy,
			StartedAt: now.Add(-s.age - time.Second), EndedAt: now.Add(-s.age),
			ValidFor: 3 * time.Minute,
		}
		if !s.healthy {
			sample.Failures = map[string]string{"ready": "not_ready"}
		}
		batch.Samples = append(batch.Samples, sample)
	}
	if err := db.Record(t.Context(), batch); err != nil {
		t.Fatal(err)
	}
	if err := db.Prune(t.Context(), now.AddDate(0, 0, -7)); err != nil {
		t.Fatal(err)
	}
	if history, err := db.History(t.Context(), stable, nil, MaxPageRows); err != nil ||
		len(history) != 1 {
		t.Fatal("the stable item lost its only transition", history, err)
	}
	if history, err := db.History(t.Context(), changing, nil, MaxPageRows); err != nil ||
		len(history) != 1 || !history[0].EndedAt.Equal(now.Add(-time.Hour)) {
		t.Fatal("old transitions of a changing item were kept", history, err)
	}
}
