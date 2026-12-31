package pbs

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

const day = 24 * time.Hour

// verifyConfig is the PBS section with the configuration defaults.
func verifyConfig() config.PBS {
	return config.PBS{
		MaxAgeSeconds:          93600,
		VerifyMaxAgeSeconds:    2764800,
		VerifyGraceSeconds:     172800,
		VerifyJobMaxAgeSeconds: 691200,
	}
}

func verified(store, kind, id string, taken, at time.Time) Snapshot {
	return Snapshot{
		Store: store, Type: kind, ID: id, Time: taken,
		Verification: VerifyOK, VerifiedAt: at,
	}
}

func snapshot(store, kind, id string, taken time.Time, state Verification) Snapshot {
	return Snapshot{Store: store, Type: kind, ID: id, Time: taken, Verification: state}
}

func okJob(store string, end time.Time) VerifyJob {
	return VerifyJob{Store: store, HasRun: true, OK: true, End: end, HasEnd: true}
}

func TestVerification(t *testing.T) {
	now := time.Date(2026, time.December, 22, 12, 0, 0, 0, time.UTC)
	recent := now.Add(-time.Hour)
	maxAge := 32 * day
	grace := 2 * day
	tests := []struct {
		name      string
		snapshots []Snapshot
		want      string
		oldest    time.Time
	}{
		{
			name: "verified",
			snapshots: []Snapshot{
				verified("truenas", "vm", "100", now.Add(-10*day), now.Add(-9*day)),
				verified("truenas", "vm", "100", recent, now.Add(-30*time.Minute)),
			},
			want:   result.OK,
			oldest: now.Add(-9 * day),
		},
		{
			name: "failed",
			snapshots: []Snapshot{
				verified("truenas", "vm", "100", recent, recent),
				snapshot("truenas", "vm", "100", now.Add(-3*day), VerifyFailed),
				snapshot("truenas", "vm", "100", now.Add(-4*day), VerifyFailed),
				snapshot("truenas", "vm", "100", now.Add(-5*day), Unverified),
			},
			want:   "verify_failed(2)",
			oldest: recent,
		},
		{
			name: "unreadable",
			snapshots: []Snapshot{
				verified("truenas", "vm", "100", recent, recent),
				snapshot("truenas", "vm", "100", now.Add(-3*day), VerifyUnreadable),
				snapshot("truenas", "vm", "100", now.Add(-5*day), Unverified),
			},
			want:   "verify_unreadable(1)",
			oldest: recent,
		},
		{
			name: "future verification",
			snapshots: []Snapshot{
				verified("truenas", "vm", "100", recent, now.Add(day)),
			},
			want: "verify_unreadable(1)",
		},
		{
			name: "only trusted times contribute to oldest verification",
			snapshots: []Snapshot{
				verified("truenas", "vm", "100", recent, now),
				verified("truenas", "vm", "100", now.Add(-day), now.Add(time.Second)),
				verified("truenas", "vm", "100", now.Add(-2*day), time.Time{}),
			},
			want:   "verify_unreadable(2)",
			oldest: now,
		},
		{
			name: "unverified within grace",
			snapshots: []Snapshot{
				verified("truenas", "vm", "100", now.Add(-3*day), now.Add(-3*day)),
				snapshot("truenas", "vm", "100", now.Add(-grace), Unverified),
			},
			want:   result.OK,
			oldest: now.Add(-3 * day),
		},
		{
			name: "unverified after grace",
			snapshots: []Snapshot{
				verified("truenas", "vm", "100", recent, recent),
				snapshot("truenas", "vm", "100", now.Add(-grace-time.Second), Unverified),
			},
			want:   "unverified(1)",
			oldest: recent,
		},
		{
			name: "only a new unverified snapshot",
			snapshots: []Snapshot{
				snapshot("truenas", "vm", "100", recent, Unverified),
			},
			want: result.OK,
		},
		{
			name: "stale at exactly max age",
			snapshots: []Snapshot{
				verified("truenas", "vm", "100", now.Add(-40*day), now.Add(-maxAge)),
				verified("truenas", "vm", "100", recent, recent),
			},
			want:   result.OK,
			oldest: now.Add(-maxAge),
		},
		{
			name: "stale past max age",
			snapshots: []Snapshot{
				verified("truenas", "vm", "100", now.Add(-40*day), now.Add(-maxAge-time.Second)),
				verified("truenas", "vm", "100", recent, recent),
			},
			want:   "verify_stale(last 32d0h, max 32d0h)",
			oldest: now.Add(-maxAge - time.Second),
		},
		{
			name: "no snapshots",
			snapshots: []Snapshot{
				verified("truenas", "vm", "101", recent, recent),
			},
			want: "no_backup",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			check := New(verifyConfig(), nil, true)
			collections := check.Evaluate(Inventory{
				Groups: []Group{
					group("truenas", "vm", "100", recent, ""),
					group("truenas", "vm", "101", recent, ""),
				},
				Snapshots: tc.snapshots,
				Jobs:      []VerifyJob{okJob("truenas", recent)},
			}, now)
			check.WritePrometheus(&buf)
			got := item(t, collections[0], "truenas/vm/100")
			if got.Results["verification"] != tc.want || got.Results["freshness"] != result.OK {
				t.Fatalf("results = %+v, want verification %s", got.Results, tc.want)
			}
			const series = oldestVerification +
				`{backup_id="100",backup_type="vm",datastore="truenas"} `
			if tc.oldest.IsZero() {
				if got.Values["oldestVerifiedAt"] != nil || strings.Contains(buf.String(), series) {
					t.Fatalf("oldest verification without one: %+v %s", got.Values, buf.String())
				}
				return
			}
			sample := series + strconv.FormatInt(tc.oldest.Unix(), 10) + "\n"
			if got.Values["oldestVerifiedAt"] != tc.oldest.Format(time.RFC3339) ||
				!strings.Contains(buf.String(), sample) {
				t.Fatalf("oldest verification = %+v, metrics %s", got.Values, buf.String())
			}
		})
	}
}

func TestVerificationCounts(t *testing.T) {
	now := time.Date(2026, time.December, 22, 12, 0, 0, 0, time.UTC)
	collections := New(verifyConfig(), nil, false).Evaluate(Inventory{
		Groups: []Group{group("truenas", "vm", "100", now, "")},
		Snapshots: []Snapshot{
			verified("truenas", "vm", "100", now.Add(-day), now.Add(-day)),
			snapshot("truenas", "vm", "100", now.Add(-3*day), VerifyFailed),
			snapshot("truenas", "vm", "100", now.Add(-4*day), VerifyUnreadable),
			snapshot("truenas", "vm", "100", now.Add(-5*day), Unverified),
			snapshot("truenas", "vm", "100", now, Unverified),
		},
	}, now)
	values := item(t, collections[0], "truenas/vm/100").Values
	for key, want := range map[string]any{
		"snapshots":                5,
		"verifiedSnapshots":        1,
		"failedVerifications":      1,
		"unreadableVerifications":  1,
		"unverifiedSnapshots":      1,
		"oldestVerifiedAgeSeconds": day.Seconds(),
	} {
		if values[key] != want {
			t.Fatalf("%s = %v, want %v (%+v)", key, values[key], want, values)
		}
	}
}

func TestVerifyJobs(t *testing.T) {
	now := time.Date(2026, time.December, 22, 12, 0, 0, 0, time.UTC)
	recent := now.Add(-time.Hour)
	maxAge := 8 * day
	stores := []Group{
		group("truenas", "vm", "100", recent, ""),
		group("offsite", "vm", "100", recent, ""),
		group("retired", "vm", "1", recent, ""),
	}
	failed := VerifyJob{Store: "truenas", HasRun: true, End: recent, HasEnd: true}
	tests := []struct {
		name   string
		groups []Group
		jobs   []VerifyJob
		want   string
		count  int
	}{
		{
			name:  "every store verified",
			jobs:  []VerifyJob{okJob("truenas", recent), okJob("offsite", recent)},
			want:  result.OK,
			count: 2,
		},
		{
			name:  "exactly max age",
			jobs:  []VerifyJob{okJob("truenas", now.Add(-maxAge)), okJob("offsite", recent)},
			want:  result.OK,
			count: 2,
		},
		{
			name: "one fresh job of two in a store",
			jobs: []VerifyJob{
				okJob("truenas", now.Add(-30*day)),
				okJob("truenas", recent),
				okJob("offsite", recent),
			},
			want:  result.OK,
			count: 3,
		},
		{
			name:  "no job",
			jobs:  []VerifyJob{okJob("truenas", recent), okJob("other", recent)},
			want:  "no_verify_job(offsite)",
			count: 1,
		},
		{
			name:  "no jobs at all",
			want:  "no_verify_job(offsite, truenas)",
			count: 0,
		},
		{
			name:  "job failed",
			jobs:  []VerifyJob{failed, okJob("truenas", recent), okJob("offsite", recent)},
			want:  "verify_job_failed(truenas)",
			count: 3,
		},
		{
			name:  "failed before missing",
			jobs:  []VerifyJob{failed},
			want:  "verify_job_failed(truenas)",
			count: 1,
		},
		{
			name: "job stale",
			jobs: []VerifyJob{
				okJob("truenas", now.Add(-maxAge-time.Second)),
				okJob("offsite", recent),
			},
			want:  "verify_job_stale(truenas, last 8d0h, max 8d0h)",
			count: 2,
		},
		{
			name: "stale stores name the oldest run",
			jobs: []VerifyJob{
				okJob("truenas", now.Add(-9*day)),
				okJob("offsite", now.Add(-10*day)),
			},
			want:  "verify_job_stale(offsite, truenas, last 10d0h, max 8d0h)",
			count: 2,
		},
		{
			name:  "job never ran",
			jobs:  []VerifyJob{{Store: "truenas"}, okJob("offsite", recent)},
			want:  "verify_job_stale(truenas, max 8d0h)",
			count: 2,
		},
		{
			name: "OK without an end time",
			jobs: []VerifyJob{
				{Store: "truenas", HasRun: true, OK: true},
				okJob("offsite", recent),
			},
			want:  "verify_job_stale(truenas, max 8d0h)",
			count: 2,
		},
		{
			name:  "end time in the future",
			jobs:  []VerifyJob{okJob("truenas", now.Add(time.Hour)), okJob("offsite", recent)},
			want:  "verify_job_stale(truenas, last 1h0m, max 8d0h)",
			count: 2,
		},
		{
			name:   "no groups",
			groups: []Group{},
			want:   result.OK,
		},
		{
			name: "many stores are counted",
			groups: []Group{
				group("a", "vm", "1", recent, ""),
				group("b", "vm", "1", recent, ""),
				group("c", "vm", "1", recent, ""),
				group("d", "vm", "1", recent, ""),
				group("e", "vm", "1", recent, ""),
				group("f", "vm", "1", recent, ""),
			},
			want: "no_verify_job(6)",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := verifyConfig()
			cfg.Exclude = []string{"retired/vm/1"}
			groups := stores
			if tc.groups != nil {
				groups = tc.groups
			}
			collection := New(cfg, nil, false).Evaluate(
				Inventory{Groups: groups, Jobs: tc.jobs},
				now,
			)[0]
			if got := collection.Results["verify_jobs"]; got != tc.want {
				t.Fatalf("verify_jobs = %s, want %s", got, tc.want)
			}
			if got := collection.Values["verifyJobs"]; got != tc.count {
				t.Fatalf("verifyJobs = %v, want %d", got, tc.count)
			}
			envelope := collection.Aggregate(result.OK, now, now)
			if envelope.Results["verify_jobs"] != tc.want ||
				(tc.want != result.OK && !strings.Contains(envelope.Summary, "verify_jobs: "+tc.want)) {
				t.Fatalf("aggregate = %+v", envelope)
			}
		})
	}
}

// fakeReader serves fixed PBS data and records the datastores it was asked for.
type fakeReader struct {
	groups    []Group
	snapshots map[string][]Snapshot
	jobs      []VerifyJob
	err       map[string]error
	stores    []string
}

func (r *fakeReader) Groups(context.Context) ([]Group, error) {
	return r.groups, r.err["groups"]
}

func (r *fakeReader) Snapshots(_ context.Context, store string) ([]Snapshot, error) {
	r.stores = append(r.stores, store)
	return r.snapshots[store], r.err["snapshots"]
}

func (r *fakeReader) VerifyJobs(context.Context) ([]VerifyJob, error) {
	return r.jobs, r.err["jobs"]
}

func TestCollectReadsMonitoredStores(t *testing.T) {
	now := time.Date(2026, time.December, 22, 12, 0, 0, 0, time.UTC)
	recent := now.Add(-time.Hour)
	reader := &fakeReader{
		groups: []Group{
			group("truenas", "vm", "100", recent, ""),
			group("offsite", "ct", "200", recent, ""),
			group("retired", "vm", "1", recent, ""),
		},
		snapshots: map[string][]Snapshot{
			"truenas": {verified("truenas", "vm", "100", recent, recent)},
			"offsite": {snapshot("offsite", "ct", "200", now.Add(-3*day), VerifyFailed)},
		},
		jobs: []VerifyJob{okJob("truenas", recent), okJob("offsite", recent)},
	}
	cfg := verifyConfig()
	cfg.Exclude = []string{"retired/vm/1"}
	check := New(cfg, reader, false)
	collections, err := check.Collect(t.Context(), func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(reader.stores, ",") != "offsite,truenas" {
		t.Fatalf("snapshots read for %q", reader.stores)
	}
	c := collections[0]
	if got := item(t, c, "truenas/vm/100").Results["verification"]; got != result.OK {
		t.Fatalf("truenas = %s", got)
	}
	if got := item(t, c, "offsite/ct/200").Results["verification"]; got != "verify_failed(1)" {
		t.Fatalf("offsite = %s", got)
	}
	if c.Results["verify_jobs"] != result.OK {
		t.Fatalf("verify_jobs = %s", c.Results["verify_jobs"])
	}
	for _, step := range []string{"snapshots", "jobs"} {
		reader.err = map[string]error{step: runner.Fail("forbidden")}
		if collections, err := check.Collect(
			t.Context(),
			func() time.Time { return now },
		); runner.Code(
			err,
		) != "forbidden" ||
			collections != nil {
			t.Fatalf("%s failure = %v, %+v", step, err, collections)
		}
	}
}

func TestUPIDStart(t *testing.T) {
	for upid, want := range map[string]int64{
		`UPID:pbs:00000274:00000185:00000023:6B0519D0:verificationjob:truenas\x3av\x2d7c39db1e\x2d61b9:root@pam:`: 0x6B0519D0,
		`UPID:pbs:00000274:00000185:00000023:6B0519D0:verify:truenas:argus@pbs!token:`:                            0x6B0519D0,
		"":                                     0,
		"garbage":                              0,
		"UPID:pbs:1:2:3:zz:verify:x:root@pam:": 0,
		"UPID:pbs:1:2:3:00000000:verify:x:root@pam:":               0,
		"UPID:pbs:1:2:3::verify:x:root@pam:":                       0,
		"UPID:pbs:1:2:3:FFFFFFFFFFFFFFFFF:verify:x:root@pam:":      0,
		"UPID:pbs:1:2:3:6B0519D0":                                  0,
		"TASK:pbs:00000274:00000185:00000023:6B0519D0:verify:x:u:": 0,
	} {
		got, ok := upidStart(upid)
		if want == 0 {
			if ok {
				t.Fatalf("%q parsed as %s", upid, got)
			}
			continue
		}
		if !ok || got.Unix() != want {
			t.Fatalf("%q = %s %v, want %d", upid, got, ok, want)
		}
	}
}
