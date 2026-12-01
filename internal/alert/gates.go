package alert

import (
	"context"
	"maps"
	"slices"
	"time"
)

const gateHistory = 10

type gate struct {
	dependsOn, routes []string
	healthy           bool
	sampled           bool
	since, last       time.Time
	generation        uint64
	history           []bool
	flap              *Incident
}

func (g *gate) recent(now time.Time, maxAge time.Duration) bool {
	return g.sampled && g.healthy && now.Sub(g.last) <= maxAge
}

func (g *gate) expire(at time.Time, maxAge time.Duration) {
	if g.healthy && !g.recent(at, maxAge) {
		g.healthy = false
		g.since = at
		g.history = nil
	}
}

func (g *gate) observe(healthy bool, at time.Time) bool {
	recovered := g.sampled && !g.healthy && healthy
	if !g.sampled || g.healthy != healthy {
		g.since = at
	}
	if recovered {
		g.generation++
	}
	g.sampled, g.healthy, g.last = true, healthy, at
	if len(g.history) == gateHistory {
		g.history = g.history[1:]
	}
	g.history = append(g.history, healthy)
	return recovered
}

func (g *gate) recoveredTwice() bool {
	var count int
	for index := 1; index < len(g.history); index++ {
		if !g.history[index-1] && g.history[index] {
			count++
		}
	}
	return count >= 2
}

func (g *gate) stable() bool {
	return len(g.history) == gateHistory && !slices.Contains(g.history, false)
}

func (e *Engine) resolveGatePaths() {
	for _, c := range e.collections {
		all := make(map[string]bool)
		var add func([]string)
		add = func(deps []string) {
			for _, name := range deps {
				if all[name] {
					continue
				}
				all[name] = true
				if g := e.gates[name]; g != nil {
					add(g.dependsOn)
				}
			}
		}
		add(c.DependsOn)
		c.DependsOn = slices.Sorted(maps.Keys(all))
	}
}

func (e *Engine) gateAge(g *gate) time.Duration {
	return e.collections[g.routes[0]].MaxAge
}

// generation returns the latest recovery boundary of every ancestor. Once a
// gate goes down, even a sample started before that outage becomes ineligible.
func (e *Engine) generation(c *collectionState, start, end time.Time) (time.Time, bool) {
	var boundary time.Time
	for _, name := range c.DependsOn {
		g := e.gates[name]
		if g == nil || !g.recent(end, e.gateAge(g)) || start.Before(g.since) {
			return time.Time{}, false
		}
		if g.since.After(boundary) {
			boundary = g.since
		}
	}
	return boundary, true
}

func (e *Engine) blocked(c *collectionState, at time.Time) string {
	for _, name := range c.DependsOn {
		g := e.gates[name]
		if g == nil || !g.recent(at, e.gateAge(g)) {
			return name
		}
	}
	return ""
}

func (e *Engine) observeGate(name string, healthy bool, at time.Time) {
	g := e.gates[name]
	if g == nil || !at.After(g.last) {
		return
	}
	g.expire(at, e.gateAge(g))
	if g.observe(healthy, at) && e.queue != nil {
		producers := make(map[string]bool)
		for _, dependent := range e.collections {
			if dependent.enabled() && slices.Contains(dependent.DependsOn, name) &&
				dependent.Producer != "" {
				producers[dependent.Producer] = true
			}
		}
		e.queue(slices.Sorted(maps.Keys(producers))...)
	}
}

func (e *Engine) flap(ctx context.Context, name string, at time.Time) {
	g := e.gates[name]
	if g == nil {
		return
	}
	routes := slices.Clone(g.routes)
	slices.Sort(routes)
	c := e.collections[routes[0]]
	if g.flap == nil {
		if !g.recoveredTwice() || e.gateHasIncident(g) || !c.enabled() {
			return
		}
		s := c.subject("")
		i := s.current
		if i == nil {
			i = e.newIncident(s, c, at)
		}
		g.flap = i
		i.Level = severity(c.Policy.Failure.Notify)
		i.Reminder = c.Policy.Failure.Reminder
		i.Failures = []Failure{{Dimension: "gate", Reason: flappingReason}}
		i.Last = at
		e.transition(ctx, i, firing, flappingReason, at)
		return
	}
	g.flap.fresh = true
	g.flap.Last = at
	e.mark(g.flap)
	if g.stable() {
		e.close(ctx, c.subject(""), g.flap, at, "healthy")
		g.flap = nil
	}
}

func (e *Engine) gateHasIncident(g *gate) bool {
	for _, route := range g.routes {
		for _, s := range e.collections[route].subjects {
			if i := s.current; i != nil && !i.Fired.IsZero() {
				return true
			}
		}
	}
	return false
}
