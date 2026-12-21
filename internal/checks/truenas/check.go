package truenas

import (
	"context"
	"io"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/zekihan/go-commons/metrics"

	"github.com/zekihan/argus/internal/config"
	"github.com/zekihan/argus/internal/result"
	"github.com/zekihan/argus/internal/runner"
)

const (
	Route       = "truenas/tasks"
	lastSuccess = "argus_truenas_task_last_success_timestamp_seconds"
)

const (
	dimensionEnabled   = "enabled"
	dimensionLastRun   = "last_run"
	dimensionFreshness = "freshness"
)

var dimensions = []string{dimensionEnabled, dimensionLastRun, dimensionFreshness}

// Reader lists the TrueNAS tasks.
type Reader interface {
	Inventory(ctx context.Context) (Inventory, error)
}

// Check evaluates TrueNAS cloud sync, scrub, snapshot and replication tasks.
type Check struct {
	config         config.TrueNAS
	api            Reader
	metricsEnabled bool
	timestamps     atomic.Pointer[metrics.Registry]
}

// New returns a TrueNAS task check.
func New(c config.TrueNAS, api Reader, metricsEnabled bool) *Check {
	return &Check{config: c, api: api, metricsEnabled: metricsEnabled}
}

func (c *Check) Name() string { return "truenas" }

func (c *Check) Describe() []result.Collection {
	collection := result.Collection{Route: Route, Check: Route, Dimensions: dimensions}
	expected := append([]string(nil), c.config.Expected...)
	sort.Strings(expected)
	for _, key := range expected {
		collection.Items = append(collection.Items, result.Item{Target: key})
	}
	return []result.Collection{collection}
}

func (c *Check) Collect(ctx context.Context, clock func() time.Time) ([]result.Collection, error) {
	inv, err := c.api.Inventory(ctx)
	if err != nil {
		return nil, err
	}
	return c.Evaluate(inv, clock())
}

// WritePrometheus exports last-success timestamps from the last evaluation.
func (c *Check) WritePrometheus(w io.Writer) {
	if timestamps := c.timestamps.Load(); timestamps != nil {
		timestamps.WritePrometheus(w)
	}
}

// task is one evaluated item before inventory rules apply.
type task struct {
	key     string
	item    result.Item
	success time.Time
}

// Evaluate turns the listings into items and applies the expected inventory,
// the exclusion list and duplicate detection.
func (c *Check) Evaluate(inv Inventory, now time.Time) ([]result.Collection, error) {
	specs, err := listed(inv)
	if err != nil {
		return nil, err
	}
	tasks := make([]task, 0, len(specs))
	for _, spec := range specs {
		if !config.TrueNASName(spec.name) {
			return nil, runner.Fail("invalid_task")
		}
		tasks = append(tasks, c.task(spec, now))
	}
	set := c.inventory(tasks)
	var timestamps *metrics.Registry
	if c.metricsEnabled {
		timestamps = metrics.New()
	}
	items := make([]result.Item, 0, len(set.keys))
	for _, key := range set.keys {
		t, ok := set.seen[key]
		switch {
		case !ok:
			items = append(items, fixed(key, "missing"))
		case set.duplicate[key]:
			items = append(items, fixed(key, "ambiguous"))
		default:
			items = append(items, t.item)
			observe(timestamps, t)
		}
	}
	if timestamps != nil {
		c.timestamps.Store(timestamps)
	}
	return []result.Collection{{
		Route: Route, Check: Route, Dimensions: dimensions,
		Results: map[string]string{"inventory": result.Inventory(set.missing, set.unexpected)},
		Items:   items,
	}}, nil
}

// taskSet is the evaluated tasks after the inventory rules.
type taskSet struct {
	seen       map[string]*task
	duplicate  map[string]bool
	missing    []string
	unexpected []string
	// Every seen and missing key, sorted.
	keys []string
}

func (c *Check) inventory(tasks []task) taskSet {
	excluded := map[string]bool{}
	for _, key := range c.config.Exclude {
		excluded[key] = true
	}
	expected := map[string]bool{}
	for _, key := range c.config.Expected {
		expected[key] = true
	}
	set := taskSet{seen: map[string]*task{}, duplicate: map[string]bool{}}
	for i := range tasks {
		t := &tasks[i]
		if excluded[t.key] {
			continue
		}
		if _, ok := set.seen[t.key]; ok {
			set.duplicate[t.key] = true
			continue
		}
		set.seen[t.key] = t
		if len(expected) > 0 && !expected[t.key] {
			set.unexpected = append(set.unexpected, t.key)
		}
	}
	for _, key := range c.config.Expected {
		if _, ok := set.seen[key]; !ok {
			set.missing = append(set.missing, key)
		}
	}
	for key := range set.seen {
		set.keys = append(set.keys, key)
	}
	set.keys = append(set.keys, set.missing...)
	sort.Strings(set.keys)
	return set
}

func fixed(key, reason string) result.Item {
	return result.Item{
		Target: key,
		Results: map[string]string{
			dimensionEnabled: reason, dimensionLastRun: reason, dimensionFreshness: reason,
		},
		Values: map[string]any{},
	}
}

func observe(reg *metrics.Registry, t *task) {
	if reg == nil || t.success.IsZero() {
		return
	}
	kind, name, _ := strings.Cut(t.key, "/")
	reg.Gauge(lastSuccess, metrics.Labels{"kind": kind, "task": name}).
		Set(float64(t.success.Unix()))
}

// spec is one listed task before evaluation.
type spec struct {
	kind    string
	name    string
	enabled string
	id      *int64
	values  map[string]any
	run     run
}

// listed returns one spec per listed object, in listing order. A cloud sync
// outside /mnt fails the whole collection.
func listed(inv Inventory) ([]spec, error) {
	var out []spec
	for _, s := range inv.CloudSyncs {
		name, ok := strings.CutPrefix(strings.TrimRight(s.Path, "/"), "/mnt/")
		if !ok {
			return nil, runner.Fail("invalid_task")
		}
		enabled := enabledReason(s.Enabled)
		if s.Enabled && s.Locked {
			enabled = result.Reason("locked")
		}
		values := map[string]any{}
		if d := result.DisplayName(s.Description); d != "" {
			values["description"] = d
		}
		out = append(
			out,
			spec{config.TrueNASCloudSync, name, enabled, &s.ID, values, jobRun(s.Job)},
		)
	}
	out = append(out, scrubs(inv)...)
	for _, s := range inv.Snapshots {
		out = append(out, spec{
			config.TrueNASSnapshot, s.Dataset, enabledReason(s.Enabled), &s.ID,
			map[string]any{},
			stateRun(s.State),
		})
	}
	for _, r := range inv.Replications {
		last := stateRun(r.State)
		if r.Job != nil && r.Job.State != "" {
			last = jobRun(r.Job)
		}
		out = append(out, spec{
			config.TrueNASReplication, r.TargetDataset, enabledReason(r.Enabled), &r.ID,
			map[string]any{},
			last,
		})
	}
	return out, nil
}

// scrubs returns one spec per scrub task and one per pool without a task.
func scrubs(inv Inventory) []spec {
	pools := map[string]Pool{}
	for _, p := range inv.Pools {
		pools[p.Name] = p
	}
	var out []spec
	scheduled := map[string]bool{}
	for _, s := range inv.ScrubTasks {
		scheduled[s.Pool] = true
		r := run{lastRun: result.Reason("pool_missing")}
		if p, ok := pools[s.Pool]; ok {
			r = scanRun(p.Scan)
		}
		out = append(
			out,
			spec{config.TrueNASScrub, s.Pool, enabledReason(s.Enabled), &s.ID, map[string]any{}, r},
		)
	}
	for _, p := range inv.Pools {
		if !scheduled[p.Name] {
			out = append(out, spec{
				config.TrueNASScrub, p.Name, result.Reason("no_task"), nil,
				map[string]any{},
				scanRun(p.Scan),
			})
		}
	}
	return out
}

func enabledReason(enabled bool) string {
	if enabled {
		return result.OK
	}
	return result.Reason("task_disabled")
}

// run is the evaluated last run of a task.
type run struct {
	lastRun string
	state   string
	// The last success, or the start of a run in progress.
	ref     time.Time
	running bool
	// When the last run finished or, without a finish time, started.
	at time.Time
}

func lastAt(dates ...Date) time.Time {
	for _, d := range dates {
		if d.Set {
			return d.Time
		}
	}
	return time.Time{}
}

// states maps every TrueNAS job, task and scan state Argus understands to the
// lowercase parameter it may report.
var states = map[string]string{
	"SUCCESS": "success", "FAILED": "failed", "ABORTED": "aborted",
	"RUNNING": "running", "WAITING": "waiting", "PENDING": "pending",
	"FINISHED": "finished", "ERROR": "error", "HOLD": "hold",
	"CANCELED": "canceled", "SCANNING": "scanning",
}

func stateName(s string) string {
	if name, ok := states[s]; ok {
		return name
	}
	return "unknown"
}

func failed(state string, at time.Time) run {
	return run{
		lastRun: result.Reason("run_failed", result.Name(stateName(state))),
		state:   stateName(state),
		at:      at,
	}
}

// jobRun evaluates a cloud sync or replication job.
func jobRun(job *Job) run {
	if job == nil || job.State == "" {
		return run{lastRun: result.Reason("no_run")}
	}
	at := lastAt(job.Finished, job.Started)
	switch job.State {
	case "SUCCESS":
		ref := job.Finished
		if !ref.Set {
			ref = job.Started
		}
		r := run{lastRun: result.OK, state: stateName(job.State), at: at}
		if ref.Set {
			r.ref = ref.Time
		}
		return r
	case "RUNNING", "WAITING":
		r := run{lastRun: result.NA, state: stateName(job.State), running: true, at: at}
		if job.Started.Set {
			r.ref = job.Started.Time
		}
		return r
	default:
		return failed(job.State, at)
	}
}

// stateRun evaluates the persisted state of a snapshot or replication task.
func stateRun(state *TaskState) run {
	if state == nil || state.State == "" || state.State == "PENDING" {
		return run{lastRun: result.Reason("no_run")}
	}
	at := lastAt(state.Datetime)
	switch state.State {
	case "FINISHED":
		r := run{lastRun: result.OK, state: stateName(state.State), at: at}
		if state.Datetime.Set {
			r.ref = state.Datetime.Time
		}
		return r
	case "RUNNING", "WAITING":
		r := run{lastRun: result.NA, state: stateName(state.State), running: true, at: at}
		if state.Datetime.Set {
			r.ref = state.Datetime.Time
		}
		return r
	default:
		return failed(state.State, at)
	}
}

// scanRun evaluates a pool's last scan as a scrub.
func scanRun(scan *Scan) run {
	if scan == nil || scan.Function != "SCRUB" {
		return run{lastRun: result.Reason("no_scrub")}
	}
	at := lastAt(scan.End, scan.Start)
	switch scan.State {
	case "FINISHED":
		if scan.Errors == nil {
			return failed("", at)
		}
		if *scan.Errors > 0 {
			return run{
				lastRun: result.Reason("scrub_errors", result.Int(*scan.Errors)),
				state:   stateName(scan.State),
				at:      at,
			}
		}
		r := run{lastRun: result.OK, state: stateName(scan.State), at: at}
		if scan.End.Set {
			r.ref = scan.End.Time
		}
		return r
	case "SCANNING":
		r := run{lastRun: result.NA, state: stateName(scan.State), running: true, at: at}
		if scan.Start.Set {
			r.ref = scan.Start.Time
		}
		return r
	case "CANCELED":
		return run{lastRun: result.Reason("scrub_canceled"), state: stateName(scan.State), at: at}
	default:
		return failed(scan.State, at)
	}
}

func (c *Check) task(sp spec, now time.Time) task {
	key, values, r := sp.kind+"/"+sp.name, sp.values, sp.run
	if sp.id != nil {
		values["taskID"] = *sp.id
	}
	if r.state != "" {
		values["state"] = r.state
	}
	if !r.at.IsZero() {
		values["lastRunAt"] = r.at.UTC().Format(time.RFC3339)
	}
	t := task{key: key, item: result.Item{Target: key, Values: values}}
	fresh := result.Reason("no_success")
	if (r.lastRun == result.OK || r.running) && !r.ref.IsZero() {
		maximum := time.Duration(c.config.MaxAge(key)) * time.Second
		age := now.Sub(r.ref)
		at := r.ref.UTC().Format(time.RFC3339)
		if r.running {
			values["runningSince"] = at
		} else {
			values["lastSuccessAt"] = at
			t.success = r.ref
		}
		values["ageSeconds"] = age.Seconds()
		switch {
		case age < 0:
			fresh = result.Reason("in_future", result.Dur(age.Seconds()))
		case age > maximum:
			fresh = result.Reason(
				"stale",
				result.Labeled("last", result.Dur(age.Seconds())),
				result.Labeled("max", result.Dur(maximum.Seconds())),
			)
		default:
			fresh = result.OK
		}
	}
	t.item.Results = result.Set(dimensions, map[string]string{
		dimensionEnabled:   sp.enabled,
		dimensionLastRun:   r.lastRun,
		dimensionFreshness: fresh,
	})
	return t
}
