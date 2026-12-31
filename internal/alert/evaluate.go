package alert

import (
	"context"
	"maps"
	"slices"
	"time"

	"github.com/zekihan/argus/internal/config"
)

func (e *Engine) evaluate(
	ctx context.Context, c *collectionState, s *subject, sample observation,
) {
	i := s.current
	if i != nil && !sample.end.After(i.Last) {
		return
	}
	if g := e.gates[c.Gate]; i != nil && g != nil && i == g.flap {
		return
	}
	if sample.unobservedItem(c, s.key.Item) {
		// A collector failure cannot confirm a restored item or move the
		// timestamp used to measure its restart gap.
		if i != nil && i.fresh {
			i.Last = sample.end
			e.mark(i)
		}
		return
	}
	failures := sample.alertFailures(c)
	opaque := sample.collectorFailure()
	if len(failures) == 0 && !continuesThroughCollectionError(i, opaque) {
		e.passing(ctx, c, s, sample)
		return
	}
	if i == nil {
		i = e.newIncident(s, c, sample.end)
		e.transition(ctx, i, pending, failureReason(failures), sample.end)
	}
	i.sampleStart = sample.start
	e.prepareFailure(c, i, sample.end)
	e.measure(c, i, sample, failures, opaque)
	if i.Level != none {
		e.transition(ctx, i, firing, failureReason(i.Failures), sample.end)
	} else if !i.Fired.IsZero() {
		e.transition(ctx, i, firing, failureReason(failures), sample.end)
	}
	e.mark(i)
}

func (sample observation) unobservedItem(c *collectionState, item string) bool {
	return item != "" && c.collectionFailed && len(sample.failures) == 1 &&
		sample.failures[0].Dimension == collectionDimension
}

func (sample observation) collectorFailure() bool {
	return len(sample.failures) == 1 && sample.failures[0].Dimension == collectionDimension &&
		len(sample.failures[0].Items) == 0
}

func continuesThroughCollectionError(i *Incident, opaque bool) bool {
	return opaque && i != nil && len(i.Windows) != 0
}

func (sample observation) alertFailures(c *collectionState) []Failure {
	var out []Failure
	for _, f := range sample.failures {
		if severity(c.Policy.ForDimension(f.Dimension).Notify) != none {
			out = append(out, f)
		}
	}
	return out
}

func resumeGap(interval time.Duration) time.Duration {
	return max(10*time.Minute, 2*interval)
}

func (e *Engine) prepareFailure(c *collectionState, i *Incident, at time.Time) {
	if !i.fresh && at.Sub(i.Last) > resumeGap(c.Interval) {
		i.CollectorRun = failureRun{}
		for dim, w := range i.Windows {
			if !w.Mature || i.delivered().Level == none {
				delete(i.Windows, dim)
			} else {
				w.Cap = ""
				w.Continuous = failureRun{}
				i.Windows[dim] = w
			}
		}
		if len(i.Windows) == 0 && i.Fired.IsZero() {
			i.Started = at
		}
	}
	i.fresh, i.Last, i.Passed = true, at, time.Time{}
}

func (e *Engine) passing(ctx context.Context, c *collectionState, s *subject, sample observation) {
	i := s.current
	if i == nil {
		return
	}
	i.sampleStart = sample.start
	at := sample.end
	if !i.fresh || i.Passed.IsZero() {
		i.Passed = at
	}
	i.fresh, i.Last = true, at
	i.Level, i.CappedBy = none, ""
	i.Windows, i.Failures, i.Items = make(map[string]window), nil, nil
	i.unknownFailures = nil
	i.CollectorRun = failureRun{}
	if i.Fired.IsZero() || at.Sub(i.Passed) >= c.Policy.ResolveAfter {
		e.close(ctx, s, i, at, "healthy")
		if g := e.gates[c.Gate]; g != nil && !i.Fired.IsZero() {
			g.state.History = []bool{true}
			e.saveGate(c.Gate, g)
		}
	} else {
		e.transition(ctx, i, resolving, "healthy", at)
	}
	e.mark(i)
}

func (e *Engine) measure(
	c *collectionState, i *Incident, sample observation, failures []Failure, opaque bool,
) {
	boundary, eligible := e.sampleGeneration(c, i.Item, sample)
	waiting := !eligible && e.awaitingGate(c, sample.end)
	promoting := e.promotionKeepsMaturity(c, i)
	current := make(map[string]window)
	for _, f := range failures {
		if _, seen := current[f.Dimension]; !seen {
			w := i.Windows[f.Dimension]
			p := c.Policy.ForDimension(f.Dimension)
			if !waiting {
				if !promoting {
					revalidateWindow(i, &w, boundary, eligible)
				}
				advanceWindow(&w, p, sample.end, boundary, eligible)
			}
			run := &w.Continuous
			if opaque {
				// Collector outages can alternate with observations of the
				// underlying failure. Keep their own count until the subject passes.
				run = &i.CollectorRun
			}
			e.advanceCap(c, &w, run, p, sample.end)
			current[f.Dimension] = w
		}
	}
	if opaque {
		failures = preserveWindows(i, current, failures, boundary, eligible, waiting)
	}
	i.Windows = current
	i.recordMatureWindows(c.Policy, failures)
}

func (e *Engine) advanceCap(
	c *collectionState, w *window, run *failureRun, p config.FailurePolicy, at time.Time,
) {
	if len(c.DependsOn) == 0 || w.Cap != "" {
		return
	}
	if run.Start.IsZero() {
		run.Start, run.Recoveries = at, e.recoveries(c)
	}
	run.Count++
	if run.Count >= p.MinFailures && at.Sub(run.Start) >= 3*p.After {
		w.Cap = e.cap(c, run.Recoveries)
		w.Mature = w.Mature || w.Cap != ""
	}
}

func (i *Incident) recordMatureWindows(policy config.Policy, failures []Failure) {
	i.Level, i.Reminder, i.CappedBy = none, 0, ""
	i.Failures = nil
	items := make(map[string]bool)
	for _, f := range failures {
		w := i.Windows[f.Dimension]
		if !w.Mature {
			continue
		}
		p := policy.ForDimension(f.Dimension)
		i.recordMature(f, p)
		if w.Cap != "" && (i.CappedBy == "" || w.Cap < i.CappedBy) {
			i.CappedBy = w.Cap
		}
		for _, item := range f.Items {
			items[item] = true
		}
	}
	i.Items = slices.Sorted(maps.Keys(items))
	i.pruneUnknownFailures()
}

func preserveWindows(
	i *Incident, current map[string]window, failures []Failure,
	boundary time.Time, eligible, waiting bool,
) []Failure {
	for dimension, w := range i.Windows {
		if dimension != collectionDimension {
			if !waiting {
				revalidateWindow(i, &w, boundary, eligible)
			}
			current[dimension] = w
		}
	}
	for _, f := range i.Failures {
		if f.Dimension != collectionDimension {
			failures = append(failures, f)
		}
	}
	return failures
}

func revalidateWindow(i *Incident, w *window, boundary time.Time, eligible bool) {
	if i.delivered().Level == none && w.Cap == "" &&
		(!eligible || w.Eligible.Before(boundary)) {
		w.Mature = false
	}
}

func (e *Engine) sampleGeneration(
	c *collectionState,
	item string,
	sample observation,
) (time.Time, bool) {
	boundary, eligible := e.generation(c, sample.start, sample.end)
	if c.hasSummary && item != "" {
		eligible = eligible && !c.collectionFailed && !sample.start.Before(c.summarySince)
		boundary = latest(boundary, c.summarySince)
	}
	return boundary, eligible
}

func (i *Incident) recordMature(f Failure, p config.FailurePolicy) {
	i.Failures = append(i.Failures, f)
	level := severity(p.Notify)
	switch {
	case level > i.Level:
		i.Level, i.Reminder = level, p.Reminder
	case level == i.Level:
		i.Reminder = min(i.Reminder, p.Reminder)
	}
}

func advanceWindow(
	w *window, p config.FailurePolicy, end, boundary time.Time, eligible bool,
) {
	if !eligible {
		w.Eligible, w.EligibleCount = time.Time{}, 0
		return
	}
	if w.Eligible.IsZero() || w.Eligible.Before(boundary) {
		w.Eligible, w.EligibleCount = end, 0
	}
	w.EligibleCount++
	if w.EligibleCount >= p.MinFailures && end.Sub(w.Eligible) >= p.After {
		w.Mature = true
	}
}

func (e *Engine) recoveries(c *collectionState) map[string]uint64 {
	if len(c.DependsOn) == 0 {
		return nil
	}
	recoveries := make(map[string]uint64, len(c.DependsOn))
	for _, name := range c.DependsOn {
		if g := e.gates[name]; g != nil {
			recoveries[name] = g.state.Generation
		}
	}
	return recoveries
}

func (e *Engine) cap(c *collectionState, recoveries map[string]uint64) string {
	for _, name := range c.DependsOn {
		start, tracked := recoveries[name]
		if g := e.gates[name]; tracked && g != nil && g.state.Generation >= start &&
			g.state.Generation-start >= 2 {
			return name
		}
	}
	return ""
}

func failureReason(failures []Failure) string {
	if len(failures) == 0 {
		return "unhealthy"
	}
	return failures[0].Reason
}

func latest(first, second time.Time) time.Time {
	if second.After(first) {
		return second
	}
	return first
}
