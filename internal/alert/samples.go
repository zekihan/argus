package alert

import (
	"context"
	"maps"
	"slices"
	"time"

	"github.com/zekihan/argus/internal/config"
	"github.com/zekihan/argus/internal/result"
	"github.com/zekihan/argus/internal/store"
)

type observation struct {
	start, end time.Time
	failures   []Failure
}

type batchObservation struct {
	start, end time.Time
	items      map[string]store.Sample
	summary    *store.Sample
}

func (c *collectionState) enabled() bool {
	return c.mode != config.ModeOff || c.Route == SelfTestCollection
}

// Observe receives a completed attempt. The batch carries one result per item
// and the source's collection-level results even when the inventory is empty.
func (e *Engine) Observe(ctx context.Context, batch store.Batch) {
	e.mu.Lock()
	defer e.mu.Unlock()

	batches := e.observations(batch)
	observedGates := e.updateGates(batches)
	for _, route := range slices.Sorted(maps.Keys(batches)) {
		c, b := e.collections[route], batches[route]
		e.observeCollection(ctx, c, b)
		if items, ok := batch.Inventory[route]; ok {
			e.reconcileInventory(ctx, c, items, b.end)
		}
	}
	for _, name := range observedGates {
		e.flap(ctx, name, e.gates[name].state.Last)
	}
}

func (e *Engine) observations(batch store.Batch) map[string]*batchObservation {
	batches := make(map[string]*batchObservation)
	add := func(sample store.Sample) *batchObservation {
		c := e.collections[sample.Collection]
		if c == nil || sample.EndedAt.Before(e.started) {
			return nil
		}
		b := batches[c.Route]
		if b == nil {
			b = &batchObservation{items: make(map[string]store.Sample)}
			batches[c.Route] = b
		}
		if sample.EndedAt.After(b.end) {
			b.start, b.end = sample.StartedAt, sample.EndedAt
		}
		return b
	}
	for _, sample := range batch.Samples {
		if b := add(sample); b != nil {
			b.items[sample.Item] = sample
		}
	}
	for _, sample := range batch.Summaries {
		if c := e.collections[sample.Collection]; c != nil && sample.EndedAt.After(c.last) {
			if b := add(sample); b != nil {
				b.summary = &sample
			}
		}
	}
	return batches
}

func (e *Engine) updateGates(batches map[string]*batchObservation) []string {
	names := make(map[string]bool)
	for route, batch := range batches {
		c := e.collections[route]
		if c.Gate != "" {
			names[c.Gate] = true
		}
		for item := range batch.items {
			if name := c.ItemSettings[item].Gate; name != "" {
				names[name] = true
			}
		}
	}
	var observed []string
	for _, name := range slices.Sorted(maps.Keys(names)) {
		g := e.gates[name]
		var at time.Time
		healthy := true
		for _, key := range g.members {
			b := batches[key.Collection]
			if b == nil {
				healthy = false
				continue
			}
			c := e.subjectCollection(key)
			if key.Item != "" {
				sample := b.items[key.Item]
				healthy = !hasAlertingFailure(c.Policy, sample, false)
				at = sample.EndedAt
			} else {
				healthy = healthy && e.gateHealthy(c, b)
				if b.end.After(at) {
					at = b.end
				}
			}
		}
		if at.After(g.state.Last) {
			e.observeGate(name, healthy, at)
			observed = append(observed, name)
		}
	}
	return observed
}

func (e *Engine) gateHealthy(c *collectionState, b *batchObservation) bool {
	var summaryOwnsCollection bool
	if b.summary != nil {
		if hasAlertingFailure(c.Policy, *b.summary, false) {
			return false
		}
		_, summaryOwnsCollection = b.summary.Failures[collectionDimension]
	}
	for _, sample := range b.items {
		if (sample.Item == "" || !e.muted(c, sample.Item, b.end)) &&
			hasAlertingFailure(c.Policy, sample, summaryOwnsCollection) {
			return false
		}
	}
	return true
}

func hasAlertingFailure(policy config.Policy, sample store.Sample, ignoreCollection bool) bool {
	for dimension := range sample.Failures {
		if ignoreCollection && dimension == collectionDimension {
			continue
		}
		if severity(policy.ForDimension(dimension).Notify) != none {
			return true
		}
	}
	return false
}

func (e *Engine) observeCollection(ctx context.Context, c *collectionState, b *batchObservation) {
	e.recordSamples(c, b)
	if !c.enabled() {
		return
	}
	if c.Unit == config.UnitCollection {
		e.observeAggregate(ctx, c, b)
		return
	}
	if b.summary != nil {
		e.evaluate(ctx, c, c.subject(""), singleObservation(*b.summary))
	}
	for _, item := range slices.Sorted(maps.Keys(b.items)) {
		e.evaluate(ctx, c.forItem(item), c.subject(item), singleObservation(b.items[item]))
	}
}

func (e *Engine) recordSamples(c *collectionState, b *batchObservation) {
	if b.summary != nil && b.end.After(c.last) {
		_, bad := b.summary.Failures[collectionDimension]
		if c.hasSummary && b.end.Sub(c.last) > c.MaxAge {
			c.summarySince = b.start
		}
		c.last, c.hasSummary, c.collectionFailed = b.end, true, bad
		state := c.item("")
		state.last, state.dimensions = b.end, b.summary.Dimensions
	}
	for _, item := range slices.Sorted(maps.Keys(b.items)) {
		sample := b.items[item]
		state := c.item(item)
		if !sample.EndedAt.After(state.last) {
			delete(b.items, item)
			continue
		}
		state.record(sample, c.forItem(item).MaxAge)
		state.last, state.dimensions = sample.EndedAt, sample.Dimensions
		state.staleAt = time.Time{}
		if c.enabled() || c.ItemSettings != nil {
			e.observeSample(sample)
		}
	}
}

func (c *collectionState) item(name string) *sampleState {
	state := c.items[name]
	if state == nil {
		state = &sampleState{}
		c.items[name] = state
	}
	return state
}

func (e *Engine) observeAggregate(ctx context.Context, c *collectionState, b *batchObservation) {
	if b.summary == nil && len(b.items) == 0 {
		return
	}
	var failures []Failure
	if b.summary != nil {
		failures = append(failures, sampleFailures("", b.summary.Failures)...)
	}
	for _, item := range slices.Sorted(maps.Keys(b.items)) {
		if e.muted(c, item, b.end) {
			continue
		}
		failed := b.items[item].Failures
		if b.summary != nil && c.collectionFailed {
			failed = maps.Clone(failed)
			delete(failed, collectionDimension)
		}
		failures = append(failures, sampleFailures(item, failed)...)
	}
	e.evaluate(ctx, c, c.subject(""), observation{b.start, b.end, failures})
}

func sampleFailures(item string, failures map[string]string) []Failure {
	out := make([]Failure, 0, len(failures))
	for _, dimension := range slices.Sorted(maps.Keys(failures)) {
		f := Failure{Dimension: dimension, Reason: result.ReasonCode(failures[dimension])}
		if item != "" {
			f.Items = []string{item}
		}
		out = append(out, f)
	}
	return out
}

func singleObservation(sample store.Sample) observation {
	return observation{
		sample.StartedAt,
		sample.EndedAt,
		sampleFailures(sample.Item, sample.Failures),
	}
}

func (e *Engine) reconcileInventory(
	ctx context.Context, c *collectionState, items []string, now time.Time,
) {
	present := map[string]bool{"": true}
	for _, item := range items {
		present[item] = true
	}
	for _, name := range slices.Sorted(maps.Keys(c.subjects)) {
		s := c.subjects[name]
		if !present[name] {
			if s.current != nil {
				s.current.fresh = true
				e.close(ctx, s, s.current, now, "removed")
			}
			delete(c.subjects, name)
		}
	}
	for item := range c.items {
		if !present[item] {
			delete(c.items, item)
		}
	}
}

// Fresh reports whether registered and discovered items have completed recent
// samples. Synthetic failures never refresh the time of a real completion.
func (e *Engine) Fresh(now time.Time) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.fresh(now)
}

func (e *Engine) fresh(now time.Time) bool {
	for _, c := range e.collections {
		if len(c.items) == 0 && !within(now, c.last, e.started, c.MaxAge) {
			return false
		}
		for name, item := range c.items {
			if !within(now, item.last, e.started, c.forItem(name).MaxAge) {
				return false
			}
		}
	}
	return true
}

func within(now, last, started time.Time, maxAge time.Duration) bool {
	if last.IsZero() {
		last = started
	}
	age := now.Sub(last)
	return age >= 0 && age <= maxAge
}

func (e *Engine) stale(ctx context.Context, now time.Time) {
	routes := slices.Sorted(maps.Keys(e.collections))
	for _, name := range slices.Sorted(maps.Keys(e.gates)) {
		g := e.gates[name]
		if g.expire(now, e.gateAge(g)) {
			e.saveGate(name, g)
		}
	}
	for _, route := range routes {
		c := e.collections[route]
		if (c.enabled() || c.ItemSettings != nil) && route != SelfTestCollection {
			e.staleCollection(ctx, c, now)
		}
	}
}

func (e *Engine) staleCollection(ctx context.Context, c *collectionState, now time.Time) {
	var aggregate bool
	for _, name := range slices.Sorted(maps.Keys(c.items)) {
		sample := c.items[name]
		item := c.forItem(name)
		if sample.last.IsZero() || now.Sub(sample.last) <= item.MaxAge ||
			(!sample.staleAt.IsZero() && now.Sub(sample.staleAt) < item.Interval) {
			continue
		}
		e.observeStale(c, name, sample)
		sample.staleAt = now
		if !item.enabled() || e.blocked(item, now) != "" {
			continue
		}
		if c.Unit == config.UnitCollection {
			aggregate = aggregate || !e.muted(c, name, now)
		} else if !c.hasSummary || name == "" {
			e.evaluate(ctx, item, c.subject(name), staleObservation(now))
		}
	}
	if aggregate {
		e.evaluate(ctx, c, c.subject(""), staleObservation(now))
	}
}

func staleObservation(now time.Time) observation {
	return observation{now, now, []Failure{{Dimension: collectionDimension, Reason: staleReason}}}
}
