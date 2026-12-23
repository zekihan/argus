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
	flapRecoveries = 3
	gateMetaPrefix = "alert.gate."
)

type gate struct {
	dependsOn []string
	members   []Key
	ready     bool
	state     gateState
	flap      *Incident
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

// flapping needs a gate that fails about one sample in three. Two isolated slow
// samples in ten minutes neither fire on their own item nor hide a dependent.
func (g *gate) flapping() bool {
	var count int
	history := g.state.History
	for index := 1; index < len(history); index++ {
		if !history[index-1] && history[index] {
			count++
		}
	}
	return count >= flapRecoveries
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
	return resumeGap(e.subjectCollection(g.members[0]).Interval)
}

func (e *Engine) resolveGatePaths() {
	for _, c := range e.collections {
		c.DependsOn = e.gatePath(c.DependsOn)
		if c.ItemSettings != nil {
			c.ItemSettings = maps.Clone(c.ItemSettings)
		}
		for name, item := range c.ItemSettings {
			item.DependsOn = e.gatePath(item.DependsOn)
			c.ItemSettings[name] = item
		}
	}
}

func (e *Engine) gatePath(deps []string) []string {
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
	add(deps)
	return slices.Sorted(maps.Keys(all))
}

func (e *Engine) gateAge(g *gate) time.Duration {
	return e.subjectCollection(g.members[0]).MaxAge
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
		for _, c := range e.collections {
			if !c.enabled() {
				continue
			}
			if slices.Contains(c.DependsOn, name) && c.Producer != "" {
				producers[c.Producer] = true
			}
			for _, item := range c.ItemSettings {
				if slices.Contains(item.DependsOn, name) && item.Producer != "" {
					producers[item.Producer] = true
				}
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
	key := g.members[0]
	for _, member := range g.members[1:] {
		if member.Collection < key.Collection {
			key = member
		}
	}
	c := e.subjectCollection(key)
	if g.flap == nil {
		if !g.flapping() || e.gateHasIncident(g) || !c.enabled() {
			return
		}
		s := c.subject(key.Item)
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
		e.close(ctx, c.subject(key.Item), g.flap, at, "healthy")
		g.flap = nil
	}
}

func (e *Engine) gateHasIncident(g *gate) bool {
	for _, key := range g.members {
		c := e.collections[key.Collection]
		if key.Item != "" {
			if s := c.subjects[key.Item]; s != nil && s.current != nil &&
				!s.current.Fired.IsZero() {
				return true
			}
			continue
		}
		for _, s := range c.subjects {
			if i := s.current; i != nil && !i.Fired.IsZero() {
				return true
			}
		}
	}
	return false
}
