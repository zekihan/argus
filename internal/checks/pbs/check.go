package pbs

import (
	"context"
	"io"
	"sort"
	"sync/atomic"
	"time"

	"github.com/zekihan/go-commons/metrics"

	"github.com/zekihan/argus/internal/config"
	"github.com/zekihan/argus/internal/result"
	"github.com/zekihan/argus/internal/runner"
)

const (
	Route              = "pbs/backups"
	lastBackup         = "argus_pbs_last_backup_timestamp_seconds"
	oldestVerification = "argus_pbs_oldest_verification_timestamp_seconds"
)

const (
	dimensionFreshness    = "freshness"
	dimensionVerification = "verification"
	// The collection-level verify job result.
	resultVerifyJobs = "verify_jobs"
	// At most this many datastores are named in a verify job result.
	maxStoreNames = 5
	// A verify job end time this far ahead of the clock still counts.
	jobClockSkew = time.Minute
)

var dimensions = []string{dimensionFreshness, dimensionVerification}

// Reader lists backup groups, each datastore's snapshots and the verify jobs.
type Reader interface {
	Groups(ctx context.Context) ([]Group, error)
	Snapshots(ctx context.Context, store string) ([]Snapshot, error)
	VerifyJobs(ctx context.Context) ([]VerifyJob, error)
}

// Inventory is one sample of the PBS API.
type Inventory struct {
	Groups    []Group
	Snapshots []Snapshot
	Jobs      []VerifyJob
}

// Check evaluates PBS backup freshness and verification.
type Check struct {
	config         config.PBS
	api            Reader
	metricsEnabled bool
	timestamps     atomic.Pointer[metrics.Registry]
}

// New returns a PBS backup check.
func New(c config.PBS, api Reader, metricsEnabled bool) *Check {
	return &Check{config: c, api: api, metricsEnabled: metricsEnabled}
}

func (c *Check) Name() string { return "pbs" }

func (c *Check) Describe() []result.Collection {
	collection := result.Collection{Route: Route, Check: Route, Dimensions: dimensions}
	for _, key := range sorted(c.config.Expected) {
		collection.Items = append(collection.Items, result.Item{Target: key})
	}
	return []result.Collection{collection}
}

func (c *Check) Collect(ctx context.Context, clock func() time.Time) ([]result.Collection, error) {
	groups, err := c.api.Groups(ctx)
	if err != nil {
		return nil, err
	}
	inventory := Inventory{Groups: groups}
	for _, store := range sortedSet(c.stores(groups)) {
		snapshots, err := c.api.Snapshots(ctx, store)
		if err != nil {
			return nil, err
		}
		inventory.Snapshots = append(inventory.Snapshots, snapshots...)
		if len(inventory.Snapshots) > maxSnapshots {
			return nil, runner.Fail("too_many")
		}
	}
	if inventory.Jobs, err = c.api.VerifyJobs(ctx); err != nil {
		return nil, err
	}
	return c.Evaluate(inventory, clock()), nil
}

// Evaluate applies freshness, verification, the expected inventory, the
// exclusion list and the datastores' verify jobs.
func (c *Check) Evaluate(inventory Inventory, now time.Time) []result.Collection {
	excluded := map[string]bool{}
	for _, key := range c.config.Exclude {
		excluded[key] = true
	}
	expected := map[string]bool{}
	for _, key := range c.config.Expected {
		expected[key] = true
	}
	seen := map[string]Group{}
	var unexpected []string
	for _, group := range inventory.Groups {
		key := group.Key()
		if excluded[key] {
			continue
		}
		if _, ok := seen[key]; ok {
			seen[key] = Group{}
			continue
		}
		seen[key] = group
		if len(expected) > 0 && !expected[key] {
			unexpected = append(unexpected, key)
		}
	}
	var missing []string
	keys := map[string]bool{}
	for key := range seen {
		keys[key] = true
	}
	for _, key := range c.config.Expected {
		if !keys[key] {
			missing = append(missing, key)
		}
		keys[key] = true
	}
	ordered := make([]string, 0, len(keys))
	for key := range keys {
		ordered = append(ordered, key)
	}
	sort.Strings(ordered)
	snapshots := map[string][]Snapshot{}
	for _, snapshot := range inventory.Snapshots {
		snapshots[snapshot.Key()] = append(snapshots[snapshot.Key()], snapshot)
	}
	jobs, jobsResult := verifyJobs(
		c.stores(inventory.Groups),
		inventory.Jobs,
		now,
		time.Duration(c.config.VerifyJobMaxAgeSeconds)*time.Second,
	)
	collection := result.Collection{
		Route: Route, Check: Route, Dimensions: dimensions,
		Results: map[string]string{
			"inventory":      result.Inventory(missing, unexpected),
			resultVerifyJobs: jobsResult,
		},
		Values: map[string]any{"verifyJobs": jobs},
		Items:  c.evaluateItems(ordered, seen, snapshots, now),
	}
	return []result.Collection{collection}
}

// WritePrometheus exports timestamps from the last successful inventory.
func (c *Check) WritePrometheus(w io.Writer) {
	if timestamps := c.timestamps.Load(); timestamps != nil {
		timestamps.WritePrometheus(w)
	}
}

// stores returns the datastores that hold at least one non-excluded group.
func (c *Check) stores(groups []Group) map[string]bool {
	excluded := map[string]bool{}
	for _, key := range c.config.Exclude {
		excluded[key] = true
	}
	stores := map[string]bool{}
	for _, group := range groups {
		if !excluded[group.Key()] {
			stores[group.Store] = true
		}
	}
	return stores
}

func (c *Check) evaluateItems(
	keys []string,
	seen map[string]Group,
	snapshots map[string][]Snapshot,
	now time.Time,
) []result.Item {
	// The registry has no deletion API. Swap a complete snapshot so concurrent
	// scrapes see one inventory and departed series are dropped.
	var timestamps *metrics.Registry
	if c.metricsEnabled {
		timestamps = metrics.New()
	}
	items := make([]result.Item, 0, len(keys))
	for _, key := range keys {
		group, ok := seen[key]
		items = append(items, c.evaluateItem(key, group, ok, snapshots[key], now, timestamps))
	}
	if timestamps != nil {
		c.timestamps.Store(timestamps)
	}
	return items
}

// evaluateItem evaluates one ordered key's freshness and verification.
func (c *Check) evaluateItem(
	key string,
	group Group,
	ok bool,
	snapshots []Snapshot,
	now time.Time,
	timestamps *metrics.Registry,
) result.Item {
	item := result.Item{Target: key, Values: map[string]any{}}
	switch {
	case !ok:
		item.Results = map[string]string{
			dimensionFreshness:    result.Reason("missing"),
			dimensionVerification: result.Reason("missing"),
		}
	case group.Store == "" && group.Type == "" && group.ID == "":
		item.Results = map[string]string{
			dimensionFreshness:    result.Reason("ambiguous"),
			dimensionVerification: result.Reason("ambiguous"),
		}
	default:
		item.Results = map[string]string{}
		if maximum, single := c.config.MaxAge(key); !single {
			item.Results[dimensionFreshness] = result.Reason("ambiguous")
		} else {
			item.Results[dimensionFreshness] = freshness(
				group, now, time.Duration(maximum)*time.Second, item.Values,
			)
			observeTimestamp(timestamps, group)
		}
		verified, oldest := c.verification(snapshots, now, item.Values)
		item.Results[dimensionVerification] = verified
		observeVerification(timestamps, group, oldest)
	}
	return item
}

func freshness(
	group Group,
	now time.Time,
	maximum time.Duration,
	values map[string]any,
) string {
	if config.PBSName(group.Guest) {
		values["guest"] = group.Guest
	}
	if !group.HasLast {
		return result.Reason("no_backup")
	}
	age := now.Sub(group.Last)
	values["lastBackupAt"] = group.Last.UTC().Format(time.RFC3339)
	values["lastBackupAgeSeconds"] = age.Seconds()
	switch {
	case age < 0:
		return result.Reason("backup_in_future", result.Dur(age.Seconds()))
	case age > maximum:
		return result.Reason(
			"backup_stale",
			result.Labeled("last", result.Dur(age.Seconds())),
			result.Labeled("max", result.Dur(maximum.Seconds())),
		)
	default:
		return result.OK
	}
}

// verificationCounts tallies a group's snapshots by verification outcome.
type verificationCounts struct {
	verified, failed, unreadable, unverified int
	// The oldest trusted verification, zero when there is none.
	oldest time.Time
}

func countVerifications(
	snapshots []Snapshot,
	now time.Time,
	grace time.Duration,
) verificationCounts {
	var counts verificationCounts
	for _, snapshot := range snapshots {
		switch snapshot.Verification {
		case VerifyOK:
			if snapshot.VerifiedAt.IsZero() || snapshot.VerifiedAt.After(now) {
				counts.unreadable++
				continue
			}
			counts.verified++
			if counts.oldest.IsZero() || snapshot.VerifiedAt.Before(counts.oldest) {
				counts.oldest = snapshot.VerifiedAt
			}
		case VerifyFailed:
			counts.failed++
		case VerifyUnreadable:
			counts.unreadable++
		case Unverified:
			if now.Sub(snapshot.Time) > grace {
				counts.unverified++
			}
		default:
			counts.unreadable++
		}
	}
	return counts
}

// verification grades a group's snapshots: any failed verification, then any
// unreadable one, then any snapshot past the grace period without one, then an
// oldest verification past the max age. It returns the oldest verification
// time, zero when no snapshot has a trusted verification.
func (c *Check) verification(
	snapshots []Snapshot,
	now time.Time,
	values map[string]any,
) (string, time.Time) {
	if len(snapshots) == 0 {
		return result.Reason("no_backup"), time.Time{}
	}
	counts := countVerifications(
		snapshots,
		now,
		time.Duration(c.config.VerifyGraceSeconds)*time.Second,
	)
	maximum := time.Duration(c.config.VerifyMaxAgeSeconds) * time.Second
	values["snapshots"] = len(snapshots)
	values["verifiedSnapshots"] = counts.verified
	values["failedVerifications"] = counts.failed
	values["unreadableVerifications"] = counts.unreadable
	values["unverifiedSnapshots"] = counts.unverified
	oldest := counts.oldest
	var age time.Duration
	if !oldest.IsZero() {
		age = now.Sub(oldest)
		values["oldestVerifiedAt"] = oldest.Format(time.RFC3339)
		values["oldestVerifiedAgeSeconds"] = age.Seconds()
	}
	switch {
	case counts.failed > 0:
		return result.Reason("verify_failed", result.Int(int64(counts.failed))), oldest
	case counts.unreadable > 0:
		return result.Reason("verify_unreadable", result.Int(int64(counts.unreadable))), oldest
	case counts.unverified > 0:
		return result.Reason("unverified", result.Int(int64(counts.unverified))), oldest
	case !oldest.IsZero() && age > maximum:
		return result.Reason(
			"verify_stale",
			result.Labeled("last", result.Dur(age.Seconds())),
			result.Labeled("max", result.Dur(maximum.Seconds())),
		), oldest
	default:
		return result.OK, oldest
	}
}

// jobState is one datastore's verify jobs.
type jobState struct {
	fresh   bool
	failed  bool
	last    time.Time
	hasLast bool
}

// add records one job of the datastore.
func (s *jobState) add(job VerifyJob, now time.Time, maximum time.Duration) {
	switch {
	case !job.HasRun:
	case !job.OK:
		s.failed = true
	case job.HasEnd:
		if !s.hasLast || job.End.After(s.last) {
			s.last, s.hasLast = job.End, true
		}
		if age := now.Sub(job.End); age >= -jobClockSkew && age <= maximum {
			s.fresh = true
		}
	default:
		// An OK run without an end time proves nothing.
	}
}

// jobStates groups the jobs of monitored datastores and counts them.
func jobStates(
	stores map[string]bool,
	jobs []VerifyJob,
	now time.Time,
	maximum time.Duration,
) (map[string]*jobState, int) {
	states := map[string]*jobState{}
	count := 0
	for _, job := range jobs {
		if !stores[job.Store] {
			continue
		}
		count++
		state := states[job.Store]
		if state == nil {
			state = &jobState{}
			states[job.Store] = state
		}
		state.add(job, now, maximum)
	}
	return states, count
}

// verifyJobs requires every monitored datastore to have a verify job, in any
// namespace, whose latest run is OK and ended within maximum. Any monitored
// job whose latest run failed fails the result first, then datastores without
// a job, then datastores whose newest OK run is too old or never happened.
// It also returns the number of jobs for monitored datastores.
func verifyJobs(
	stores map[string]bool,
	jobs []VerifyJob,
	now time.Time,
	maximum time.Duration,
) (int, string) {
	states, count := jobStates(stores, jobs, now, maximum)
	var failed, missing, stale []string
	oldest, allRan := time.Time{}, true
	for _, store := range sortedSet(stores) {
		state := states[store]
		switch {
		case state == nil:
			missing = append(missing, store)
			continue
		case state.failed:
			failed = append(failed, store)
		default:
		}
		if state.fresh {
			continue
		}
		stale = append(stale, store)
		if !state.hasLast {
			allRan = false
		} else if oldest.IsZero() || state.last.Before(oldest) {
			oldest = state.last
		}
	}
	switch {
	case len(failed) > 0:
		return count, result.Reason("verify_job_failed", storeParams(failed)...)
	case len(missing) > 0:
		return count, result.Reason("no_verify_job", storeParams(missing)...)
	case len(stale) > 0:
		params := storeParams(stale)
		if allRan {
			params = append(params, result.Labeled("last", result.Dur(now.Sub(oldest).Seconds())))
		}
		params = append(params, result.Labeled("max", result.Dur(maximum.Seconds())))
		return count, result.Reason("verify_job_stale", params...)
	default:
		return count, result.OK
	}
}

// storeParams names a few safe datastores, or counts them.
func storeParams(stores []string) []result.Param {
	if len(stores) > maxStoreNames {
		return []result.Param{result.Int(int64(len(stores)))}
	}
	params := make([]result.Param, 0, len(stores))
	for _, store := range stores {
		if !config.PBSName(store) {
			return []result.Param{result.Int(int64(len(stores)))}
		}
		params = append(params, result.Name(store))
	}
	return params
}

func observeTimestamp(reg *metrics.Registry, group Group) {
	if reg == nil || !group.HasLast {
		return
	}
	reg.Gauge(lastBackup, metrics.Labels{
		"datastore":   group.Store,
		"backup_type": group.Type,
		"backup_id":   group.ID,
	}).Set(float64(group.Last.Unix()))
}

func observeVerification(reg *metrics.Registry, group Group, oldest time.Time) {
	if reg == nil || oldest.IsZero() {
		return
	}
	reg.Gauge(oldestVerification, metrics.Labels{
		"datastore":   group.Store,
		"backup_type": group.Type,
		"backup_id":   group.ID,
	}).Set(float64(oldest.Unix()))
}

func sortedSet(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for key := range set {
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}

func sorted(keys []string) []string {
	out := append([]string(nil), keys...)
	sort.Strings(out)
	return out
}
