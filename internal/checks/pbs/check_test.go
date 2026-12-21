package pbs

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/zekihan/go-commons/metrics"

	"github.com/zekihan/argus/internal/config"
	"github.com/zekihan/argus/internal/result"
	"github.com/zekihan/argus/internal/runner"
)

func group(store, kind, id string, last time.Time, guest string) Group {
	g := Group{Store: store, Type: kind, ID: id, Guest: guest}
	if !last.IsZero() {
		g.Last, g.HasLast = last.UTC(), true
	}
	return g
}

func eval(
	t *testing.T,
	cfg config.PBS,
	groups []Group,
	now time.Time,
	metricsOut io.Writer,
) result.Collection {
	t.Helper()
	check := New(cfg, nil, metricsOut != nil)
	collections := check.Evaluate(Inventory{Groups: groups}, now)
	if metricsOut != nil {
		check.WritePrometheus(metricsOut)
	}
	if len(collections) != 1 || collections[0].Route != Route {
		t.Fatalf("collections = %+v", collections)
	}
	return collections[0]
}

func item(t *testing.T, c result.Collection, target string) result.Item {
	t.Helper()
	found, ok := c.Find(target)
	if !ok {
		t.Fatalf("missing item %s in %+v", target, c.Items)
	}
	return found
}

func TestFreshnessEdges(t *testing.T) {
	now := time.Date(2026, time.November, 23, 12, 0, 0, 0, time.UTC)
	maxAgeWindow := 26 * time.Hour
	last := now.Add(-maxAgeWindow)
	cfg := config.PBS{MaxAgeSeconds: int(maxAgeWindow / time.Second)}
	var buf bytes.Buffer
	secret := "argus@pbs!token:super-secret-value" //nolint:gosec // Synthetic test credential, never leaves the fixture.
	collection := eval(t, cfg, []Group{
		group("truenas", "vm", "100", last, "web"),
		group("truenas", "vm", "101", last.Add(-time.Second), ""),
		group("truenas", "vm", "102", now.Add(time.Minute), ""),
		group("truenas", "ct", "200", time.Time{}, secret),
		group("truenas", "host", "pve-1", last, "not a name"),
	}, now, &buf)
	if got := item(
		t,
		collection,
		"truenas/vm/100",
	); got.Results["freshness"] != result.OK ||
		got.Values["guest"] != "web" {
		t.Fatalf("exact max age = %+v", got)
	}
	if got := item(t, collection, "truenas/vm/101").Results["freshness"]; !strings.HasPrefix(
		got,
		"backup_stale(",
	) {
		t.Fatalf("just over max = %s", got)
	}
	if got := item(t, collection, "truenas/vm/102").Results["freshness"]; !strings.HasPrefix(
		got,
		"backup_in_future(",
	) {
		t.Fatalf("future = %s", got)
	}
	noBackup := item(t, collection, "truenas/ct/200")
	if noBackup.Results["freshness"] != "no_backup" || noBackup.Values["guest"] != nil {
		t.Fatalf("no backup = %+v", noBackup)
	}
	if item(t, collection, "truenas/host/pve-1").Values["guest"] != nil {
		t.Fatal("unsafe comment became a guest name")
	}
	text := buf.String()
	if !strings.Contains(
		text,
		`argus_pbs_last_backup_timestamp_seconds{backup_id="100",backup_type="vm",datastore="truenas"}`,
	) ||
		strings.Contains(text, "super-secret") ||
		strings.Contains(text, `backup_id="200"`) {
		t.Fatalf("metrics = %s", text)
	}
}

func TestPBSMetricDropsTimestampForGroupWithoutBackup(t *testing.T) {
	now := time.Date(2026, time.November, 23, 12, 0, 0, 0, time.UTC)
	last := now.Add(-time.Hour)
	check := New(config.PBS{MaxAgeSeconds: 93600}, nil, true)
	const series = `argus_pbs_last_backup_timestamp_seconds{backup_id="100",backup_type="vm",datastore="truenas"}`

	check.Evaluate(Inventory{Groups: []Group{group("truenas", "vm", "100", last, "")}}, now)
	var buf bytes.Buffer
	check.WritePrometheus(&buf)
	if !strings.Contains(buf.String(), series+" "+strconv.FormatInt(last.Unix(), 10)+"\n") {
		t.Fatalf("initial metrics = %s", buf.String())
	}

	collections := check.Evaluate(
		Inventory{Groups: []Group{group("truenas", "vm", "100", time.Time{}, "")}},
		now,
	)
	if got := item(t, collections[0], "truenas/vm/100").Results["freshness"]; got != "no_backup" {
		t.Fatalf("group without a backup = %s", got)
	}
	buf.Reset()
	check.WritePrometheus(&buf)
	if strings.Contains(buf.String(), series) {
		t.Fatalf("metric for a group without a backup was still exported: %s", buf.String())
	}
}

// inventoryReader serves its groups, each with one snapshot verified an hour
// ago, and one OK verify job per datastore that finished an hour ago.
type inventoryReader struct {
	groups []Group
	err    error
}

func (r *inventoryReader) Groups(context.Context) ([]Group, error) {
	return r.groups, r.err
}

func (r *inventoryReader) Snapshots(_ context.Context, store string) ([]Snapshot, error) {
	var out []Snapshot
	for _, g := range r.groups {
		if g.Store == store {
			out = append(out, Snapshot{
				Store: g.Store, Type: g.Type, ID: g.ID, Time: g.Last,
				Verification: VerifyOK, VerifiedAt: time.Now().Add(-time.Hour),
			})
		}
	}
	return out, nil
}

func (r *inventoryReader) VerifyJobs(context.Context) ([]VerifyJob, error) {
	seen := map[string]bool{}
	var out []VerifyJob
	for _, g := range r.groups {
		if !seen[g.Store] {
			seen[g.Store] = true
			out = append(out, VerifyJob{
				Store: g.Store, HasRun: true, OK: true,
				End: time.Now().Add(-time.Hour), HasEnd: true,
			})
		}
	}
	return out, nil
}

func TestPBSMetricFollowsSuccessfulInventory(t *testing.T) {
	last := time.Now().Truncate(time.Second).Add(-time.Hour)
	next := last.Add(time.Minute)
	vm := group("truenas", "vm", "100", last, "")
	ct := group("truenas", "ct", "100", last, "")
	ctUpdated := group("truenas", "ct", "100", next, "")
	vmReturned := group("truenas", "vm", "100", next, "")
	const vmSeries = lastBackup + `{backup_id="100",backup_type="vm",datastore="truenas"} `
	const ctSeries = lastBackup + `{backup_id="100",backup_type="ct",datastore="truenas"} `
	previous := strconv.FormatInt(last.Unix(), 10)
	current := strconv.FormatInt(next.Unix(), 10)

	api := &inventoryReader{}
	cfg := verifyConfig()
	cfg.Expected = []string{vm.Key(), ct.Key()}
	reg := metrics.New()
	r := runner.New(slog.New(slog.DiscardHandler), "test", nil, time.Minute)
	r.SetMetrics(reg)
	r.Add(New(cfg, api, true), runner.Timing{Timeout: time.Second, MaxAge: time.Minute})
	handler := r.MetricsHandler(reg.Server("").Handler)

	tests := []struct {
		name   string
		groups []Group
		err    error
		health string
		want   []string
	}{
		{
			name:   "initial",
			groups: []Group{vm, ct},
			health: "1",
			want:   []string{vmSeries + previous, ctSeries + previous},
		},
		{
			name:   "failure",
			err:    runner.Fail("forbidden"),
			health: "0",
			want:   []string{vmSeries + previous, ctSeries + previous},
		},
		{
			name:   "missing",
			groups: []Group{ctUpdated},
			health: "0",
			want:   []string{ctSeries + current},
		},
		{
			name:   "returns",
			groups: []Group{vmReturned, ctUpdated},
			health: "1",
			want:   []string{vmSeries + current, ctSeries + current},
		},
		{
			name:   "ambiguous",
			groups: []Group{vm, vmReturned, ctUpdated},
			health: "0",
			want:   []string{ctSeries + current},
		},
		{name: "empty", health: "0"},
	}
	for _, step := range tests {
		api.groups, api.err = step.groups, step.err
		r.Refresh(t.Context(), "pbs")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(
			rec,
			httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", nil),
		)
		wantHealth := `argus_collection_healthy{collection="pbs/backups"} ` + step.health + "\n"
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), wantHealth) {
			t.Fatalf("%s: metrics status %d, want %s", step.name, rec.Code, wantHealth)
		}
		var got []string
		for line := range strings.Lines(rec.Body.String()) {
			if strings.HasPrefix(line, lastBackup+"{") {
				got = append(got, strings.TrimSuffix(line, "\n"))
			}
		}
		slices.Sort(got)
		slices.Sort(step.want)
		if !slices.Equal(got, step.want) {
			t.Fatalf("%s: timestamps = %q, want %q", step.name, got, step.want)
		}
	}
}

func TestExpectedExcludeAndDuplicates(t *testing.T) {
	now := time.Date(2026, time.November, 23, 12, 0, 0, 0, time.UTC)
	last := now.Add(-time.Hour)
	cfg := config.PBS{
		MaxAgeSeconds: 93600,
		Expected:      []string{"truenas/vm/100", "truenas/vm/404"},
		Exclude:       []string{"truenas/ct/9"},
	}
	var buf bytes.Buffer
	collection := eval(t, cfg, []Group{
		group("truenas", "vm", "100", last, ""),
		group("truenas", "vm", "100", last, ""),
		group("truenas", "vm", "7", last, "extra"),
		group("truenas", "ct", "9", last.Add(-100*time.Hour), "retired"),
	}, now, &buf)
	for target, want := range map[string]string{
		"truenas/vm/100": "ambiguous",
		"truenas/vm/404": "missing",
	} {
		got := item(t, collection, target).Results
		if got["freshness"] != want || got["verification"] != want {
			t.Fatalf("%s = %+v, want %s", target, got, want)
		}
	}
	if collection.Results["inventory"] == result.OK {
		t.Fatalf("inventory = %s", collection.Results["inventory"])
	}
	if _, ok := collection.Find("truenas/ct/9"); ok {
		t.Fatal("excluded group was reported")
	}
	if strings.Contains(buf.String(), `backup_id="9"`) ||
		strings.Contains(buf.String(), "retired") {
		t.Fatalf("excluded group was exported: %s", buf.String())
	}
	open := eval(
		t,
		config.PBS{MaxAgeSeconds: 93600},
		[]Group{group("truenas", "vm", "7", last, "")},
		now,
		nil,
	)
	if open.Results["inventory"] != result.OK {
		t.Fatalf("discovered group without an expected list = %s", open.Results["inventory"])
	}
}

func TestMaxAgeOverride(t *testing.T) {
	now := time.Date(2026, time.November, 23, 12, 0, 0, 0, time.UTC)
	weekly := 8*24*time.Hour + 2*time.Hour
	cfg := config.PBS{
		MaxAgeSeconds: 26 * 3600,
		MaxAgeOverrides: []config.PBSMaxAgeOverride{
			{Match: "truenas/vm/401*", MaxAgeSeconds: int(weekly / time.Second)},
			{Match: "truenas/vm/402*", MaxAgeSeconds: int(weekly / time.Second)},
		},
	}
	collection := eval(t, cfg, []Group{
		group("truenas", "vm", "40101", now.Add(-weekly), ""),
		group("truenas", "vm", "40102", now.Add(-weekly-time.Second), ""),
		group("truenas", "vm", "40205", now.Add(-7*24*time.Hour), ""),
		group("truenas", "vm", "104", now.Add(-26*time.Hour), ""),
		group("truenas", "vm", "105", now.Add(-26*time.Hour-time.Second), ""),
		group("truenas", "ct", "116", now.Add(-time.Hour), ""),
	}, now, nil)
	if got := item(t, collection, "truenas/vm/40101").Results["freshness"]; got != result.OK {
		t.Fatalf("weekly limit = %s", got)
	}
	if got := item(t, collection, "truenas/vm/40102").Results["freshness"]; !strings.HasPrefix(
		got,
		"backup_stale(",
	) {
		t.Fatalf("past weekly limit = %s", got)
	}
	if got := item(t, collection, "truenas/vm/40205").Results["freshness"]; got != result.OK {
		t.Fatalf("second weekly glob = %s", got)
	}
	if got := item(t, collection, "truenas/vm/104").Results["freshness"]; got != result.OK {
		t.Fatalf("nightly limit = %s", got)
	}
	if got := item(t, collection, "truenas/vm/105").Results["freshness"]; !strings.HasPrefix(
		got,
		"backup_stale(",
	) {
		t.Fatalf("past nightly limit = %s", got)
	}
	if got := item(t, collection, "truenas/ct/116").Results["freshness"]; got != result.OK {
		t.Fatalf("unmatched group = %s", got)
	}
}
