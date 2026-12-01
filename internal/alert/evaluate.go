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
	failures := alertingFailures(c.Policy, sample.failures, s.selfTest)
	if len(failures) == 0 {
		e.passing(ctx, c, s, sample.end)
		return
	}
	if i == nil {
		i = e.newIncident(s, c, sample.end)
		e.transition(ctx, i, pending, failureReason(failures), sample.end)
	}
	e.prepareFailure(c, i, sample.end)
	e.measure(c, i, sample, failures)
	if i.Level != none || s.selfTest && hasMatureWindow(i) {
		e.transition(ctx, i, firing, failureReason(i.Failures), sample.end)
	} else if !i.Fired.IsZero() {
		e.transition(ctx, i, firing, failureReason(failures), sample.end)
	}
	e.mark(i)
}

func alertingFailures(policy config.Policy, failed []Failure, selfTest bool) []Failure {
	var out []Failure
	for _, f := range failed {
		if selfTest || policy.ForDimension(f.Dimension).Notify != config.NotifyNone {
			out = append(out, f)
		}
	}
	return out
}

func (e *Engine) prepareFailure(c *collectionState, i *Incident, at time.Time) {
	if !i.fresh {
		maxGap := max(10*time.Minute, 2*c.Interval)
		gap := at.Sub(i.Last)
		for dim, w := range i.Windows {
			if gap > maxGap && !w.Mature {
				delete(i.Windows, dim)
				continue
			}
			w.Recoveries = make(map[string]uint64)
			for _, name := range c.DependsOn {
				if g := e.gates[name]; g != nil {
					w.Recoveries[name] = g.generation
				}
			}
			if len(c.DependsOn) > 0 {
				w.Eligible, w.EligibleCount = time.Time{}, 0
				w.Cap = ""
			}
			i.Windows[dim] = w
		}
		if len(i.Windows) == 0 && i.Fired.IsZero() {
			i.Started = at
		}
	}
	i.fresh, i.Last, i.Passed = true, at, time.Time{}
}

func (e *Engine) passing(ctx context.Context, c *collectionState, s *subject, at time.Time) {
	i := s.current
	if i == nil {
		return
	}
	if !i.fresh || i.Passed.IsZero() {
		i.Passed = at
	}
	i.fresh, i.Last = true, at
	i.Level, i.CappedBy = none, ""
	i.Windows, i.Failures, i.Items = make(map[string]window), nil, nil
	if i.Fired.IsZero() || at.Sub(i.Passed) >= c.Policy.ResolveAfter {
		e.close(ctx, s, i, at, "healthy")
		if g := e.gates[c.Gate]; g != nil && !i.Fired.IsZero() {
			g.history = []bool{true}
		}
	} else {
		e.transition(ctx, i, resolving, "healthy", at)
	}
	e.mark(i)
}

func (e *Engine) measure(
	c *collectionState, i *Incident, sample observation, failures []Failure,
) {
	boundary, eligible := e.sampleGeneration(c, i.Item, sample)
	current := make(map[string]window)
	for _, f := range failures {
		if _, duplicate := current[f.Dimension]; duplicate {
			continue
		}
		w := i.Windows[f.Dimension]
		p := c.Policy.ForDimension(f.Dimension)
		if i.delivered().Level == none && w.Cap == "" &&
			(!eligible || w.Eligible.Before(boundary)) {
			w.Mature = false
		}
		e.advanceWindow(c, &w, p, sample.end, boundary, eligible)
		current[f.Dimension] = w
	}
	i.Windows = current
	i.Level, i.Reminder, i.CappedBy = none, 0, ""
	i.Failures = i.Failures[:0]
	items := make(map[string]bool)
	for _, f := range failures {
		w := current[f.Dimension]
		if !w.Mature {
			continue
		}
		p := c.Policy.ForDimension(f.Dimension)
		i.recordMature(f, p)
		if w.Cap != "" && (i.CappedBy == "" || w.Cap < i.CappedBy) {
			i.CappedBy = w.Cap
		}
		for _, item := range f.Items {
			items[item] = true
		}
	}
	i.Items = slices.Sorted(maps.Keys(items))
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

func (e *Engine) advanceWindow(
	c *collectionState, w *window, p config.FailurePolicy, end, boundary time.Time, eligible bool,
) {
	if w.Start.IsZero() {
		w.Start = end
		w.Recoveries = make(map[string]uint64)
		for _, name := range c.DependsOn {
			if g := e.gates[name]; g != nil {
				w.Recoveries[name] = g.generation
			}
		}
	}
	w.Count++
	if eligible {
		if w.Eligible.IsZero() || w.Eligible.Before(boundary) {
			w.Eligible, w.EligibleCount = end, 0
		}
		w.EligibleCount++
		if w.EligibleCount >= p.MinFailures && end.Sub(w.Eligible) >= p.After {
			w.Mature = true
		}
	} else {
		w.Eligible, w.EligibleCount = time.Time{}, 0
	}
	if w.Cap == "" && w.Count >= p.MinFailures && end.Sub(w.Start) >= 3*p.After {
		w.Cap = e.cap(c, w)
		w.Mature = w.Mature || w.Cap != ""
	}
}

func (e *Engine) cap(c *collectionState, w *window) string {
	if w.Recoveries == nil {
		return ""
	}
	for _, name := range c.DependsOn {
		if g := e.gates[name]; g != nil && g.generation-w.Recoveries[name] >= 2 {
			return name
		}
	}
	return ""
}

func hasMatureWindow(i *Incident) bool {
	for _, w := range i.Windows {
		if w.Mature {
			return true
		}
	}
	return false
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
