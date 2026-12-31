// Package runner schedules each check's collections, keeps the last published
// sample, and renders routes so that every check fails closed on a stale
// sample, an API error, a 403 or a missing expected item.
package runner

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/zekihan/go-commons/metrics"

	"github.com/zekihan/argus/internal/config"
	"github.com/zekihan/argus/internal/kube"
	"github.com/zekihan/argus/internal/result"
	"github.com/zekihan/argus/internal/store"
)

// Check collects one or more collections per sample.
type Check interface {
	Name() string
	// Describe returns the static route families with their configured
	// inventory targets, served before the first sample completes.
	Describe() []result.Collection
	// Collect reads and evaluates one sample. Clock gives the evaluation
	// time; checks call it after their API reads.
	Collect(ctx context.Context, clock func() time.Time) ([]result.Collection, error)
}

// pollDelay lets a check customize the wait after an attempt. The runner calls
// it under the same lock as Collect.
type pollDelay interface {
	NextPollDelay(interval time.Duration, now time.Time, err error) time.Duration
}

// FailureError is a collection failure with a fixed reason code.
type FailureError struct {
	Code   string
	Source string // Optional fixed source label for logs.
}

func (f *FailureError) Error() string { return "collection failed: " + f.Code }

// Fail returns a FailureError for a fixed reason code.
func Fail(code string) error { return &FailureError{Code: result.Reason(code)} }

// Code maps a collection error to a fixed reason code, never its text.
func Code(err error) string {
	if failure, ok := errors.AsType[*FailureError](err); ok {
		return failure.Code
	}
	if kerr, ok := errors.AsType[*kube.Error](err); ok {
		return kerr.Code
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return kube.CodeTimeout
	}
	return "collection_error"
}

// HealthSource reports the outcome of API requests made since a time.
type HealthSource interface {
	Health(since time.Time) kube.Health
}

// Timing is one check's schedule.
type Timing struct {
	Interval, Timeout, MaxAge time.Duration
}

type entry struct {
	check  Check
	timing Timing

	refresh     sync.Mutex
	mu          sync.RWMutex
	described   []result.Collection
	firstSeen   *FirstSeen
	collections []result.Collection
	sampledAt   time.Time
	attemptedAt time.Time
	failure     string
	summaries   map[string]string
	queued      chan struct{}
}

type Runner struct {
	logger         *slog.Logger
	version        string
	api            HealthSource
	apiMaxAge      time.Duration
	entries        []*entry
	scheduled      map[string]*scheduledCollection
	scheduledSince time.Time
	reg            *metrics.Registry
	store          *store.Store
	sampleSink     func(context.Context, store.Batch)
	alertStatus    func(time.Time, map[string]string, map[string]any) []string

	prober        Prober
	probeInterval time.Duration
	probeTimeout  time.Duration
	probeQueued   chan struct{}
}

// New returns a runner. Api may be nil when no check talks to Kubernetes.
func New(logger *slog.Logger, version string, api HealthSource, apiMaxAge time.Duration) *Runner {
	return &Runner{logger: logger, version: version, api: api, apiMaxAge: apiMaxAge}
}

// Add registers a check. Call before Run.
func (r *Runner) Add(check Check, timing Timing) {
	e := &entry{
		check:     check,
		timing:    timing,
		described: check.Describe(),
		summaries: map[string]string{},
		queued:    make(chan struct{}, 1),
	}
	if timers, ok := check.(interface{ FirstSeen() *FirstSeen }); ok {
		e.firstSeen = timers.FirstSeen()
	}
	r.entries = append(r.entries, e)
}

// Prober makes one lightweight authenticated API request.
type Prober interface {
	Probe(ctx context.Context) error
}

// ProbeEvery probes the API on its own interval, so the apiserver result does
// not depend on how often the checks poll.
func (r *Runner) ProbeEvery(prober Prober, interval, timeout time.Duration) {
	r.prober, r.probeInterval, r.probeTimeout = prober, interval, timeout
	r.probeQueued = make(chan struct{}, 1)
}

func (r *Runner) SetSampleSink(sink func(context.Context, store.Batch)) { r.sampleSink = sink }

func (r *Runner) SetAlertStatus(
	status func(time.Time, map[string]string, map[string]any) []string,
) {
	r.alertStatus = status
}

// QueueNow coalesces immediate requests, including one follow-up to an
// attempt that is already running.
func (r *Runner) QueueNow(names ...string) {
	for _, name := range names {
		if name == config.APIServerGate {
			requestRefresh(r.probeQueued)
		}
		for _, e := range r.entries {
			if e.check.Name() == name {
				requestRefresh(e.queued)
			}
		}
	}
}

func requestRefresh(queued chan struct{}) {
	select {
	case queued <- struct{}{}:
	default:
	}
}

func pollCheck(ctx context.Context, queued <-chan struct{}, run func() time.Duration) {
	for ctx.Err() == nil {
		select {
		case <-queued:
		default:
		}
		timer := time.NewTimer(run())
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-queued:
			timer.Stop()
		case <-timer.C:
		}
	}
}

// Run polls every check on its own interval until ctx is canceled.
func (r *Runner) Run(ctx context.Context) {
	var wg sync.WaitGroup
	wg.Go(func() { r.retireCollections(ctx) })
	if r.prober != nil {
		wg.Go(func() {
			pollCheck(ctx, r.probeQueued, func() time.Duration {
				r.probeAPI(ctx)
				return r.probeInterval
			})
		})
	}
	for _, e := range r.entries {
		wg.Go(func() {
			pollCheck(ctx, e.queued, func() time.Duration { return r.refreshEntry(ctx, e) })
		})
	}
	wg.Wait()
}

// Refresh collects one sample of the named check.
func (r *Runner) Refresh(ctx context.Context, name string) bool {
	for _, e := range r.entries {
		if e.check.Name() == name {
			r.refreshEntry(ctx, e)
			return true
		}
	}
	return false
}

// Lookup renders /v1/<path>, where path is a collection route or a route
// followed by an item target.
func (r *Runner) Lookup(path string, now time.Time) (int, any) {
	for _, e := range r.entries {
		e.mu.RLock()
		code, body, found := r.lookupEntry(e, path, now)
		e.mu.RUnlock()
		if found {
			return code, body
		}
	}
	return r.lookupScheduled(path, now)
}

// Index lists every route with its verdict. Its own health reflects only the
// process: API reachability and whether every check is still sampling.
func (r *Runner) Index(now time.Time) (int, Index) {
	routes := map[string]string{}
	unhealthy := 0
	var stalled []string
	names := make([]string, 0, len(r.entries))
	for _, e := range r.entries {
		names = append(names, e.check.Name())
		e.mu.RLock()
		status, sampled := e.status(now)
		if e.attemptedAt.IsZero() || now.Sub(e.attemptedAt) > e.timing.MaxAge {
			stalled = append(stalled, e.check.Name())
		}
		for _, d := range e.described {
			c := e.collection(d)
			aggregate := c.Aggregate(status, sampled, now)
			routes["/v1/"+c.Route] = aggregate.Summary
			if !aggregate.Healthy {
				unhealthy++
			}
			for target, summary := range aggregate.Items {
				routes["/v1/"+c.Route+"/"+target] = summary
			}
		}
		e.mu.RUnlock()
	}
	for _, route := range slices.Sorted(maps.Keys(r.scheduled)) {
		c := r.scheduled[route]
		names = append(names, route)
		c.mu.RLock()
		aggregate := c.aggregate(now)
		if c.stalled(now, r.scheduledSince) {
			stalled = append(stalled, route)
		}
		c.mu.RUnlock()
		routes["/v1/"+route] = aggregate.Summary
		if !aggregate.Healthy {
			unhealthy++
		}
		for item, summary := range aggregate.Items {
			routes["/v1/"+route+"/"+item] = summary
		}
	}
	results := map[string]string{config.APIServerGate: r.apiserver(now), "sample_fresh": result.OK}
	if len(stalled) > 0 {
		sort.Strings(stalled)
		results["sample_fresh"] = result.Reason("stale") + ": " + strings.Join(stalled, ", ")
	}
	order := []string{config.APIServerGate, "sample_fresh"}
	values := map[string]any{
		"version":              r.version,
		"checks":               names,
		"routes":               len(routes),
		"unhealthyCollections": unhealthy,
	}
	if r.store != nil {
		health := r.store.Health()
		results["store"], values["store"] = health.Result(), health
		order = append(order, "store")
	}
	if r.alertStatus != nil {
		order = append(order, r.alertStatus(now, results, values)...)
	}
	summary := result.Summarize(results, order)
	healthy := summary == result.OK
	at := now.UTC()
	envelope := result.Envelope{
		Check:      "argus",
		Healthy:    healthy,
		ObservedAt: &at,
		Summary:    summary,
		Results:    results,
		Values:     values,
	}
	return httpStatus(healthy), Index{Envelope: envelope, Routes: routes}
}

// status is the collection result for an entry at now.
func (e *entry) status(now time.Time) (string, time.Time) {
	switch {
	case e.failure != "":
		return e.failure, e.sampledAt
	case e.sampledAt.IsZero():
		return result.Pending, e.sampledAt
	}
	age := now.Sub(e.sampledAt)
	if age < -time.Minute || age > e.timing.MaxAge {
		return result.Reason(
			"stale",
			result.Labeled("age", result.Dur(age.Seconds())),
			result.Labeled("max", result.Dur(e.timing.MaxAge.Seconds())),
		), e.sampledAt
	}
	return result.OK, e.sampledAt
}

// collection returns the published collection for a described route. Before
// the first sample every dimension is pending; a route a published sample
// omitted is missing. Neither ever renders a dimension as ok.
func (e *entry) collection(d result.Collection) result.Collection {
	if e.collections == nil {
		return unsampled(d, result.Pending, false)
	}
	if c, ok := findCollection(e.collections, d.Route); ok {
		return c
	}
	return unsampled(d, result.Reason("missing"), true)
}

func unsampled(d result.Collection, value string, missing bool) result.Collection {
	c := d
	c.Results = map[string]string{"inventory": value}
	if missing {
		c.Results["collection"] = value
	}
	c.Items = make([]result.Item, len(d.Items))
	for i, item := range d.Items {
		results := map[string]string{}
		for _, dim := range d.Dimensions {
			results[dim] = value
		}
		if missing {
			results["collection"] = value
		}
		c.Items[i] = result.Item{Target: item.Target, Results: results, Values: map[string]any{}}
	}
	for _, dim := range d.Dimensions {
		c.Results[dim] = value
	}
	return c
}

func findCollection(collections []result.Collection, route string) (result.Collection, bool) {
	for _, c := range collections {
		if c.Route == route {
			return c, true
		}
	}
	return result.Collection{}, false
}

// The API, index and transition metrics all render the same inventory. Keep
// the original sample for history, which records one collection failure per
// missing item instead of a failure for each of its unobserved dimensions.
func (e *entry) publication(collected []result.Collection) []result.Collection {
	published := make([]result.Collection, len(e.described))
	for i, d := range e.described {
		c, found := findCollection(collected, d.Route)
		if !found {
			published[i] = unsampled(d, result.Reason("missing"), true)
			continue
		}
		published[i] = includeExpected(c, d)
	}
	return published
}

func includeExpected(c, d result.Collection) result.Collection {
	if len(d.Items) == 0 {
		return c
	}
	positions := make(map[string]int, len(c.Items))
	for i, item := range c.Items {
		positions[item.Target] = i
	}
	var missing []string
	for _, expected := range d.Items {
		i, found := positions[expected.Target]
		if found && c.Items[i].Results != nil {
			continue
		}
		if len(missing) == 0 {
			c.Items = slices.Clone(c.Items)
		}
		missing = append(missing, expected.Target)
		item := result.Item{Target: expected.Target, Results: map[string]string{}}
		for _, dim := range d.Dimensions {
			item.Results[dim] = result.Reason("missing")
		}
		if found {
			c.Items[i] = item
		} else {
			c.Items = append(c.Items, item)
		}
	}
	if inventory := c.Results["inventory"]; len(missing) > 0 &&
		(inventory == "" || result.Healthy(inventory)) {
		results := make(map[string]string, len(c.Results)+1)
		maps.Copy(results, c.Results)
		results["inventory"] = result.Inventory(missing, nil)
		c.Results = results
	}
	return c
}

// Envelopes renders every aggregate of the named check.
func (r *Runner) Envelopes(name string, now time.Time) []result.Envelope {
	var out []result.Envelope
	for _, e := range r.entries {
		if e.check.Name() != name {
			continue
		}
		e.mu.RLock()
		status, sampled := e.status(now)
		for _, d := range e.described {
			out = append(out, e.collection(d).Aggregate(status, sampled, now))
		}
		e.mu.RUnlock()
	}
	return out
}

func (r *Runner) probeAPI(ctx context.Context) {
	start := time.Now()
	probeCtx, cancel := context.WithTimeout(ctx, r.probeTimeout)
	err := r.prober.Probe(probeCtx)
	cancel()
	end := time.Now()
	status := r.apiserver(end)
	if err != nil {
		r.logger.DebugContext(ctx, "API probe failed")
		status = kube.CodeOf(err)
	}
	if (r.sampleSink == nil && r.store == nil) || ctx.Err() != nil {
		return
	}
	dimensions := map[string]string{"api": status}
	batch := store.Batch{
		Producer: config.APIServerGate, Owner: collectionOwner,
		Samples: []store.Sample{{
			Collection: config.APIServerGate, StartedAt: start, EndedAt: end, ValidFor: r.apiMaxAge,
			Dimensions: dimensions, Failures: failures(dimensions, result.OK, nil),
			Healthy: result.Healthy(status), Latency: new(end.Sub(start)), EveryAttempt: true,
		}},
	}
	if r.sampleSink != nil {
		r.sampleSink(ctx, batch)
	}
	if r.store != nil {
		r.persistSamples(ctx, batch)
	}
}

func (r *Runner) refreshEntry(ctx context.Context, e *entry) time.Duration {
	e.refresh.Lock()
	defer e.refresh.Unlock()
	var attempt *timerAttempt
	if r.store != nil && e.firstSeen != nil {
		attempt = r.prepareTimers(ctx, e)
	}
	collectCtx, cancel := context.WithTimeout(ctx, e.timing.Timeout)
	startedAt := time.Now()
	collections, err := e.check.Collect(collectCtx, time.Now)
	completedAt := time.Now()
	if err == nil {
		err = collectCtx.Err()
		deadline, _ := collectCtx.Deadline()
		if err == nil && !completedAt.Before(deadline) {
			err = context.DeadlineExceeded
		}
	}
	cancel()
	delay := e.timing.Interval
	if check, ok := e.check.(pollDelay); ok {
		delay = check.NextPollDelay(delay, completedAt, err)
	}
	var timers *store.Timers
	if attempt != nil {
		timers = attempt.finish(err == nil)
	}
	previous := e.collections
	e.mu.Lock()
	e.attemptedAt = completedAt
	if err != nil {
		e.failure = Code(err)
		e.mu.Unlock()
		r.observeFailure(e.described)
		r.record(ctx, e, previous, nil, startedAt, completedAt, e.failure, nil)
		// Only fixed codes and source labels are logged.
		attrs := []slog.Attr{
			slog.String("check", e.check.Name()),
			slog.String("code", e.failure),
		}
		if failure, ok := errors.AsType[*FailureError](err); ok && failure.Source != "" {
			attrs = append(attrs, slog.String("source", failure.Source))
		}
		r.logger.LogAttrs(collectCtx, slog.LevelError, "Collection failed", attrs...)
		return delay
	}
	e.collections, e.sampledAt, e.failure = e.publication(collections), startedAt, ""
	e.mu.Unlock()
	items, unhealthy := 0, 0
	for _, c := range e.collections {
		aggregate := c.Aggregate(result.OK, startedAt, startedAt)
		r.observeCollection(c.Route, aggregate.Healthy)
		r.transition(e, "/v1/"+c.Route, aggregate.Summary)
		for target, summary := range aggregate.Items {
			items++
			if summary != result.OK {
				unhealthy++
			}
			r.transition(e, "/v1/"+c.Route+"/"+target, summary)
		}
	}
	r.record(ctx, e, previous, collections, startedAt, completedAt, result.OK, timers)
	r.logger.InfoContext(collectCtx,
		"Sample published",
		slog.String("check", e.check.Name()),
		slog.Int("items", items),
		slog.Int("unhealthy", unhealthy),
	)
	return delay
}

func httpStatus(healthy bool) int {
	if healthy {
		return http.StatusOK
	}
	return http.StatusServiceUnavailable
}

// Index is the /v1/checks body: every route and its verdict, plus the
// process-level apiserver and sample_fresh results.
type Index struct {
	result.Envelope

	Routes map[string]string `json:"routes"`
}

// transition logs a route whose verdict changed. Summaries hold only reason codes.
func (r *Runner) transition(e *entry, route, summary string) {
	if previous, ok := e.summaries[route]; ok && previous == summary {
		return
	}
	e.summaries[route] = summary
	if summary == result.OK {
		r.logger.Info("Route healthy", slog.String("route", route))
	} else {
		r.logger.Warn(
			"Route unhealthy",
			slog.String("route", route),
			slog.String("summary", summary),
		)
	}
}

func (r *Runner) lookupEntry(e *entry, path string, now time.Time) (int, any, bool) {
	status, sampled := e.status(now)
	// Longest route first, so a target never shadows a deeper route.
	described := append([]result.Collection(nil), e.described...)
	sort.Slice(
		described,
		func(i, j int) bool { return len(described[i].Route) > len(described[j].Route) },
	)
	for _, d := range described {
		c := e.collection(d)
		if path == d.Route {
			envelope := c.Aggregate(status, sampled, now)
			return httpStatus(envelope.Healthy), envelope, true
		}
		target, ok := strings.CutPrefix(path, d.Route+"/")
		if !ok || d.Singleton || target == "" {
			continue
		}
		item, found := c.Find(target)
		if !found {
			return http.StatusNotFound, map[string]string{"reason": "unknown item"}, true
		}
		envelope := c.ItemEnvelope(item, status, sampled, now)
		return httpStatus(envelope.Healthy), envelope, true
	}
	return 0, nil, false
}

func (r *Runner) apiserver(now time.Time) string {
	if r.api == nil {
		return result.NA
	}
	// Permission outcomes count within the longest sample lifetime, so a
	// slow check's last success is still current between its polls.
	window := r.apiMaxAge
	for _, e := range r.entries {
		window = max(window, e.timing.MaxAge)
	}
	h := r.api.Health(now.Add(-window))
	switch {
	// The latest outcome decides: a failure after the last success trips the
	// gate at once, and a success after it clears it.
	case !h.LastFailure.IsZero() && h.LastFailure.After(h.LastSuccess):
		return h.FailureCode
	case h.ForbiddenPaths > 0 && h.OKPaths == 0:
		// Every resource read is refused: RBAC-wide failure.
		return kube.CodeForbidden
	case !h.LastSuccess.IsZero() && now.Sub(h.LastSuccess) <= r.apiMaxAge:
		return result.OK
	case h.LastSuccess.IsZero():
		return result.Pending
	}
	return result.Reason("stale")
}
