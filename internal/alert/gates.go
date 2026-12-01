package alert

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"time"
)

const (
	gateHistory    = 10
	gateMetaPrefix = "alert.gate."
)

type gate struct {
	dependsOn, routes []string
	ready             bool
	state             gateState
	flap              *Incident
}

type gateState struct {
	Healthy    bool      `json:"healthy"`
	Since      time.Time `json:"since"`
	Last       time.Time `json:"last"`
	Generation uint64    `json:"generation"`
	History    []bool    `json:"history"`
}

func (g *gate) recent(now time.Time, maxAge time.Duration) bool {
	return g.ready && g.state.Healthy && now.Sub(g.state.Last) <= maxAge
}

func (g *gate) expire(at time.Time, maxAge time.Duration) bool {
	if !g.ready || !g.state.Healthy || g.recent(at, maxAge) {
		return false
	}
	g.state.Healthy = false
	g.state.Since = at
	g.record(false)
	return true
}

func (g *gate) observe(healthy bool, at time.Time, maxGap time.Duration) bool {
	state := &g.state
	if !g.ready && at.Sub(state.Last) > maxGap {
		*state = gateState{Generation: state.Generation}
	}
	recovered := !state.Last.IsZero() && !state.Healthy && healthy
	if state.Last.IsZero() || state.Healthy != healthy {
		state.Since = at
	}
	if recovered {
		state.Generation++
	}
	g.ready, state.Healthy, state.Last = true, healthy, at
	g.record(healthy)
	return recovered
}

func (g *gate) record(healthy bool) {
	if len(g.state.History) == gateHistory {
		g.state.History = g.state.History[1:]
	}
	g.state.History = append(g.state.History, healthy)
}

func (g *gate) recoveredTwice() bool {
	var count int
	history := g.state.History
	for index := 1; index < len(history); index++ {
		if !history[index-1] && history[index] {
			count++
		}
	}
	return count >= 2
}

func (g *gate) stable() bool {
	return len(g.state.History) == gateHistory && !slices.Contains(g.state.History, false)
}

func (e *Engine) restoreGates(meta map[string]string) {
	for name, g := range e.gates {
		if raw := meta[gateMetaPrefix+name]; raw != "" {
			var state gateState
			if json.Unmarshal([]byte(raw), &state) == nil && len(state.History) <= gateHistory &&
				!state.Last.After(e.started) {
				g.state = state
			}
		}
	}
}

func (e *Engine) saveGate(name string, g *gate) {
	if e.db == nil {
		return
	}
	raw, err := json.Marshal(g.state)
	if err != nil {
		panic("invalid internal gate state")
	}
	e.modeWrites[gateMetaPrefix+name] = string(raw)
}

func (e *Engine) awaitingGate(c *collectionState, at time.Time) bool {
	var waiting bool
	for _, name := range c.DependsOn {
		g := e.gates[name]
		if g == nil || !g.state.Healthy {
			return false
		}
		if !g.ready {
			if at.Sub(g.state.Last) > e.gateGap(g) {
				return false
			}
			waiting = true
		} else if !g.recent(at, e.gateAge(g)) {
			return false
		}
	}
	return waiting
}

func (e *Engine) gateGap(g *gate) time.Duration {
	return resumeGap(e.collections[g.routes[0]].Interval)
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
		if g == nil || !g.recent(end, e.gateAge(g)) || start.Before(g.state.Since) {
			return time.Time{}, false
		}
		if g.state.Since.After(boundary) {
			boundary = g.state.Since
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
	if g == nil || !at.After(g.state.Last) {
		return
	}
	g.expire(at, e.gateAge(g))
	recovered := g.observe(healthy, at, e.gateGap(g))
	e.saveGate(name, g)
	if recovered && e.queue != nil {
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
