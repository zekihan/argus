package truenas

import (
	"bytes"
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/zekihan/argus/internal/config"
	"github.com/zekihan/argus/internal/result"
	"github.com/zekihan/argus/internal/runner"
)

var now = time.Date(2026, time.December, 22, 12, 0, 0, 0, time.UTC)

func at(d time.Duration) Date { return Date{Time: now.Add(-d), Set: true} }

func defaults() config.TrueNAS {
	return config.TrueNAS{
		CloudSyncMaxAgeSeconds: 93600, SnapshotMaxAgeSeconds: 93600,
		ReplicationMaxAgeSeconds: 93600, ScrubMaxAgeSeconds: 35 * 86400,
	}
}

func evaluate(t *testing.T, cfg config.TrueNAS, inv Inventory) result.Collection {
	t.Helper()
	collections, err := New(cfg, nil, false).Evaluate(inv, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(collections) != 1 || collections[0].Route != Route {
		t.Fatalf("collections = %+v", collections)
	}
	return collections[0]
}

func results(t *testing.T, c result.Collection, target string) map[string]string {
	t.Helper()
	found, ok := c.Find(target)
	if !ok {
		t.Fatalf("missing item %s in %+v", target, c.Items)
	}
	return found.Results
}

func want(t *testing.T, c result.Collection, target, enabled, lastRun, freshness string) {
	t.Helper()
	got := results(t, c, target)
	for dim, expected := range map[string]string{
		dimensionEnabled: enabled, dimensionLastRun: lastRun, dimensionFreshness: freshness,
	} {
		if !strings.HasPrefix(got[dim], expected) {
			t.Errorf("%s %s = %q, want prefix %q", target, dim, got[dim], expected)
		}
	}
}

func TestCloudSyncSemantics(t *testing.T) {
	c := evaluate(t, defaults(), Inventory{CloudSyncs: []CloudSync{
		{
			ID:      1,
			Path:    "/mnt/fvault/ok",
			Enabled: true,
			Job:     &Job{State: "SUCCESS", Started: at(2 * time.Hour), Finished: at(time.Hour)},
		},
		{
			ID:      2,
			Path:    "/mnt/fvault/edge",
			Enabled: true,
			Job:     &Job{State: "SUCCESS", Finished: at(26 * time.Hour)},
		},
		{
			ID:      3,
			Path:    "/mnt/fvault/stale",
			Enabled: true,
			Job:     &Job{State: "SUCCESS", Finished: at(26*time.Hour + time.Second)},
		},
		{
			ID:      4,
			Path:    "/mnt/fvault/failed",
			Enabled: true,
			Job:     &Job{State: "FAILED", Finished: at(time.Hour)},
		},
		{ID: 5, Path: "/mnt/fvault/aborted", Enabled: true, Job: &Job{State: "ABORTED"}},
		{ID: 6, Path: "/mnt/fvault/never", Enabled: true},
		{
			ID:      7,
			Path:    "/mnt/fvault/running",
			Enabled: true,
			Job:     &Job{State: "RUNNING", Started: at(time.Hour)},
		},
		{
			ID:      8,
			Path:    "/mnt/fvault/stuck",
			Enabled: true,
			Job:     &Job{State: "RUNNING", Started: at(30 * time.Hour)},
		},
		{
			ID:      9,
			Path:    "/mnt/fvault/disabled",
			Enabled: false,
			Job:     &Job{State: "SUCCESS", Finished: at(time.Hour)},
		},
		{
			ID:      10,
			Path:    "/mnt/fvault/locked",
			Enabled: true,
			Locked:  true,
			Job:     &Job{State: "SUCCESS", Finished: at(time.Hour)},
		},
		{
			ID:      11,
			Path:    "/mnt/fvault/future",
			Enabled: true,
			Job:     &Job{State: "SUCCESS", Finished: at(-time.Hour)},
		},
		{ID: 12, Path: "/mnt/fvault/odd", Enabled: true, Job: &Job{State: "EXPLODED"}},
		{
			ID:      13,
			Path:    "/mnt/fvault/trailing/",
			Enabled: true,
			Job:     &Job{State: "SUCCESS", Finished: at(time.Hour)},
		},
	}})
	want(t, c, "cloudsync/fvault/ok", "ok", "ok", "ok")
	want(t, c, "cloudsync/fvault/edge", "ok", "ok", "ok")
	want(t, c, "cloudsync/fvault/stale", "ok", "ok", "stale(last 1d2h, max 1d2h)")
	want(t, c, "cloudsync/fvault/failed", "ok", "run_failed(failed)", "no_success")
	want(t, c, "cloudsync/fvault/aborted", "ok", "run_failed(aborted)", "no_success")
	want(t, c, "cloudsync/fvault/never", "ok", "no_run", "no_success")
	want(t, c, "cloudsync/fvault/running", "ok", result.NA, "ok")
	want(t, c, "cloudsync/fvault/stuck", "ok", result.NA, "stale(")
	want(t, c, "cloudsync/fvault/disabled", "task_disabled", "ok", "ok")
	want(t, c, "cloudsync/fvault/locked", "locked", "ok", "ok")
	want(t, c, "cloudsync/fvault/future", "ok", "ok", "in_future(")
	want(t, c, "cloudsync/fvault/odd", "ok", "run_failed(unknown)", "no_success")
	want(t, c, "cloudsync/fvault/trailing", "ok", "ok", "ok")
	if c.Results["inventory"] != result.OK {
		t.Fatalf("inventory = %s", c.Results["inventory"])
	}
	item, _ := c.Find("cloudsync/fvault/ok")
	if item.Values["taskID"] != int64(1) || item.Values["state"] != "success" ||
		item.Values["lastSuccessAt"] != now.Add(-time.Hour).Format(time.RFC3339) ||
		item.Values["lastRunAt"] != now.Add(-time.Hour).Format(time.RFC3339) {
		t.Fatalf("values = %+v", item.Values)
	}
	running, _ := c.Find("cloudsync/fvault/running")
	if running.Values["runningSince"] == nil || running.Values["lastSuccessAt"] != nil {
		t.Fatalf("running values = %+v", running.Values)
	}
}

func TestScrubSemantics(t *testing.T) {
	finished := func(end time.Duration, n int64) *Scan {
		return &Scan{
			Function: "SCRUB",
			State:    "FINISHED",
			Start:    at(end + time.Hour),
			End:      at(end),
			Errors:   new(n),
		}
	}
	c := evaluate(t, defaults(), Inventory{
		ScrubTasks: []ScrubTask{
			{ID: 1, Pool: "fvault", Enabled: true},
			{ID: 2, Pool: "vault", Enabled: true},
			{ID: 3, Pool: "errors", Enabled: true},
			{ID: 4, Pool: "canceled", Enabled: true},
			{ID: 5, Pool: "scanning", Enabled: true},
			{ID: 6, Pool: "resilvered", Enabled: true},
			{ID: 7, Pool: "gone", Enabled: true},
			{ID: 8, Pool: "off", Enabled: false},
			{ID: 9, Pool: "noerrors", Enabled: true},
		},
		Pools: []Pool{
			{Name: "fvault", Scan: finished(24*time.Hour, 0)},
			{Name: "vault", Scan: finished(36*24*time.Hour, 0)},
			{Name: "errors", Scan: finished(time.Hour, 3)},
			{
				Name: "canceled",
				Scan: &Scan{Function: "SCRUB", State: "CANCELED", Start: at(time.Hour)},
			},
			{
				Name: "scanning",
				Scan: &Scan{
					Function: "SCRUB",
					State:    "SCANNING",
					Start:    at(time.Hour),
				},
			},
			{
				Name: "resilvered",
				Scan: &Scan{
					Function: "RESILVER",
					State:    "FINISHED",
					End:      at(time.Hour),
					Errors:   new(int64(0)),
				},
			},
			{Name: "off", Scan: finished(time.Hour, 0)},
			{
				Name: "noerrors",
				Scan: &Scan{Function: "SCRUB", State: "FINISHED", End: at(time.Hour)},
			},
			{Name: "unscheduled", Scan: finished(time.Hour, 0)},
			{Name: "fresh"},
		},
	})
	want(t, c, "scrub/fvault", "ok", "ok", "ok")
	want(t, c, "scrub/vault", "ok", "ok", "stale(last 36d0h, max 35d0h)")
	want(t, c, "scrub/errors", "ok", "scrub_errors(3)", "no_success")
	want(t, c, "scrub/canceled", "ok", "scrub_canceled", "no_success")
	want(t, c, "scrub/scanning", "ok", result.NA, "ok")
	want(t, c, "scrub/resilvered", "ok", "no_scrub", "no_success")
	want(t, c, "scrub/gone", "ok", "pool_missing", "no_success")
	want(t, c, "scrub/off", "task_disabled", "ok", "ok")
	want(t, c, "scrub/noerrors", "ok", "run_failed(unknown)", "no_success")
	want(t, c, "scrub/unscheduled", "no_task", "ok", "ok")
	want(t, c, "scrub/fresh", "no_task", "no_scrub", "no_success")
}

func TestSnapshotAndReplicationSemantics(t *testing.T) {
	c := evaluate(t, defaults(), Inventory{
		Snapshots: []SnapshotTask{
			{
				ID:      1,
				Dataset: "fvault/ok",
				Enabled: true,
				State:   &TaskState{State: "FINISHED", Datetime: at(time.Hour)},
			},
			{
				ID:      2,
				Dataset: "fvault/error",
				Enabled: true,
				State:   &TaskState{State: "ERROR", Datetime: at(time.Hour)},
			},
			{ID: 3, Dataset: "fvault/pending", Enabled: true, State: &TaskState{State: "PENDING"}},
			{ID: 4, Dataset: "fvault/none", Enabled: true},
			{
				ID:      5,
				Dataset: "fvault/running",
				Enabled: true,
				State:   &TaskState{State: "RUNNING", Datetime: at(time.Minute)},
			},
			{
				ID:      6,
				Dataset: "fvault/off",
				Enabled: false,
				State:   &TaskState{State: "FINISHED", Datetime: at(time.Hour)},
			},
			{
				ID:      7,
				Dataset: "fvault/old",
				Enabled: true,
				State:   &TaskState{State: "FINISHED", Datetime: at(27 * time.Hour)},
			},
		},
		Replications: []Replication{
			{
				ID:            1,
				TargetDataset: "vault/job",
				Enabled:       true,
				State:         &TaskState{State: "ERROR"},
				Job:           &Job{State: "SUCCESS", Finished: at(time.Hour)},
			},
			{
				ID:            2,
				TargetDataset: "vault/state",
				Enabled:       true,
				State:         &TaskState{State: "FINISHED", Datetime: at(time.Hour)},
			},
			{
				ID:            3,
				TargetDataset: "vault/hold",
				Enabled:       true,
				State:         &TaskState{State: "HOLD", Datetime: at(time.Hour)},
			},
			{
				ID:            4,
				TargetDataset: "vault/failed",
				Enabled:       true,
				Job:           &Job{State: "FAILED", Finished: at(time.Hour)},
			},
			{
				ID:            5,
				TargetDataset: "vault/off",
				Enabled:       false,
				Job:           &Job{State: "SUCCESS", Finished: at(time.Hour)},
			},
		},
	})
	want(t, c, "snapshot/fvault/ok", "ok", "ok", "ok")
	want(t, c, "snapshot/fvault/error", "ok", "run_failed(error)", "no_success")
	want(t, c, "snapshot/fvault/pending", "ok", "no_run", "no_success")
	want(t, c, "snapshot/fvault/none", "ok", "no_run", "no_success")
	want(t, c, "snapshot/fvault/running", "ok", result.NA, "ok")
	want(t, c, "snapshot/fvault/off", "task_disabled", "ok", "ok")
	want(t, c, "snapshot/fvault/old", "ok", "ok", "stale(")
	want(t, c, "replication/vault/job", "ok", "ok", "ok")
	want(t, c, "replication/vault/state", "ok", "ok", "ok")
	want(t, c, "replication/vault/hold", "ok", "run_failed(hold)", "no_success")
	want(t, c, "replication/vault/failed", "ok", "run_failed(failed)", "no_success")
	want(t, c, "replication/vault/off", "task_disabled", "ok", "ok")
}

func TestOverridesInventoryAndDuplicates(t *testing.T) {
	cfg := defaults()
	cfg.MaxAgeOverrides = []config.TrueNASMaxAgeOverride{
		{Target: "cloudsync/fvault/weekly", MaxAgeSeconds: 8 * 86400},
	}
	cfg.Expected = []string{
		"cloudsync/fvault/weekly",
		"cloudsync/fvault/dup",
		"snapshot/fvault/missing",
	}
	cfg.Exclude = []string{"cloudsync/fvault/retired"}
	ok := &Job{State: "SUCCESS", Finished: at(3 * 24 * time.Hour)}
	c := evaluate(t, cfg, Inventory{CloudSyncs: []CloudSync{
		{ID: 1, Path: "/mnt/fvault/weekly", Enabled: true, Job: ok},
		{ID: 2, Path: "/mnt/fvault/dup", Enabled: true, Job: ok},
		{ID: 3, Path: "/mnt/fvault/dup", Enabled: true, Job: ok},
		{ID: 4, Path: "/mnt/fvault/retired", Enabled: false},
		{ID: 5, Path: "/mnt/fvault/extra", Enabled: true, Job: ok},
	}})
	want(t, c, "cloudsync/fvault/weekly", "ok", "ok", "ok")
	want(t, c, "cloudsync/fvault/dup", "ambiguous", "ambiguous", "ambiguous")
	want(t, c, "snapshot/fvault/missing", "missing", "missing", "missing")
	want(t, c, "cloudsync/fvault/extra", "ok", "ok", "stale(")
	if _, found := c.Find("cloudsync/fvault/retired"); found {
		t.Fatal("an excluded task was evaluated")
	}
	if got := c.Results["inventory"]; got != "missing(1): snapshot/fvault/missing; unexpected(1): cloudsync/fvault/extra" {
		t.Fatalf("inventory = %s", got)
	}
}

func TestUnsafeNamesFailTheCollection(t *testing.T) {
	for name, inv := range map[string]Inventory{
		"outside mnt": {CloudSyncs: []CloudSync{{Path: "/etc/passwd"}}},
		"space":       {Snapshots: []SnapshotTask{{Dataset: "fvault/my data"}}},
		"empty":       {Replications: []Replication{{TargetDataset: ""}}},
		"traversal":   {CloudSyncs: []CloudSync{{Path: "/mnt/../etc"}}},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := New(
				defaults(),
				nil,
				false,
			).Evaluate(inv, now); runner.Code(
				err,
			) != "invalid_task" {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

func TestDescriptionIsSanitized(t *testing.T) {
	c := evaluate(t, defaults(), Inventory{CloudSyncs: []CloudSync{
		{
			ID:          1,
			Path:        "/mnt/fvault/a",
			Enabled:     true,
			Description: "B2 <script>\n" + strings.Repeat("x", 100),
			Job:         &Job{State: "SUCCESS", Finished: at(time.Hour)},
		},
	}})
	item, _ := c.Find("cloudsync/fvault/a")
	d, _ := item.Values["description"].(string)
	if len(d) > 64 || strings.ContainsAny(d, "<>\n") {
		t.Fatalf("description = %q", d)
	}
}

type reader struct {
	inv Inventory
	err error
}

func (r *reader) Inventory(context.Context) (Inventory, error) { return r.inv, r.err }

func TestMetricsFollowSuccessfulInventory(t *testing.T) {
	last := time.Now().Truncate(time.Second).Add(-time.Hour)
	inv := Inventory{
		CloudSyncs: []CloudSync{
			{
				ID:      1,
				Path:    "/mnt/fvault/a",
				Enabled: true,
				Job:     &Job{State: "SUCCESS", Finished: Date{Time: last, Set: true}},
			},
		},
		Snapshots: []SnapshotTask{
			{ID: 1, Dataset: "fvault/b", Enabled: true, State: &TaskState{State: "ERROR"}},
		},
	}
	api := &reader{inv: inv}
	check := New(defaults(), api, true)
	if _, err := check.Collect(t.Context(), time.Now); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	check.WritePrometheus(&buf)
	series := lastSuccess + `{kind="cloudsync",task="fvault/a"} ` + strconv.FormatInt(
		last.Unix(),
		10,
	)
	if !strings.Contains(buf.String(), series) || strings.Contains(buf.String(), "fvault/b") {
		t.Fatalf("metrics = %s", buf.String())
	}
	api.err = runner.Fail("forbidden")
	if _, err := check.Collect(t.Context(), time.Now); err == nil {
		t.Fatal("collection error was swallowed")
	}
	buf.Reset()
	check.WritePrometheus(&buf)
	if !strings.Contains(buf.String(), series) {
		t.Fatalf("failed collection dropped the last snapshot: %s", buf.String())
	}
	api.err = nil
	api.inv = Inventory{}
	if _, err := check.Collect(t.Context(), time.Now); err != nil {
		t.Fatal(err)
	}
	buf.Reset()
	check.WritePrometheus(&buf)
	if strings.Contains(buf.String(), lastSuccess) {
		t.Fatalf("departed task kept its series: %s", buf.String())
	}
	buf.Reset()
	disabled := New(defaults(), &reader{inv: inv}, false)
	if _, err := disabled.Collect(t.Context(), time.Now); err != nil {
		t.Fatal(err)
	}
	disabled.WritePrometheus(&buf)
	if buf.Len() != 0 {
		t.Fatalf("metrics disabled but exported: %s", buf.String())
	}
}

func TestDescribeListsExpected(t *testing.T) {
	cfg := defaults()
	cfg.Expected = []string{"scrub/vault", "cloudsync/fvault/a"}
	described := New(cfg, nil, false).Describe()
	if len(described) != 1 || len(described[0].Items) != 2 ||
		described[0].Items[0].Target != "cloudsync/fvault/a" {
		t.Fatalf("describe = %+v", described)
	}
}

func TestDateDecoding(t *testing.T) {
	var d Date
	if err := d.UnmarshalJSON([]byte(`{"$date": 1797822030000}`)); err != nil || !d.Set ||
		!d.Time.Equal(time.UnixMilli(1797822030000)) {
		t.Fatalf("date = %+v, %v", d, err)
	}
	if err := d.UnmarshalJSON([]byte(`null`)); err != nil || d.Set {
		t.Fatalf("null = %+v, %v", d, err)
	}
	for _, bad := range []string{`"2026-12-22"`, `{}`, `{"$date": -1}`, `{"$date": "x"}`, `{"$date": 1.5}`} {
		if err := d.UnmarshalJSON([]byte(bad)); err == nil {
			t.Fatalf("%s decoded", bad)
		}
	}
}
