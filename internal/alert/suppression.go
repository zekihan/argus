package alert

import (
	"context"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/zekihan/argus/internal/config"
)

func (s Suppression) active() bool {
	return s.Gate != "" || s.Collection != "" || !s.MaintenanceSince.IsZero() ||
		!s.MuteSince.IsZero()
}

func (e *Engine) updateSuppression(i *Incident, now time.Time) {
	c := e.collections[i.Collection]
	if c == nil || i.State == closed || i.selfTest() || i.deliveryTest() {
		return
	}
	old := i.Suppression
	gate := e.suppressionGate(c.forItem(i.Item), i, now)
	i.Suppression.GateSince = since(gate != old.Gate, gate != "", old.GateSince, now)
	i.Suppression.Gate = gate

	summaryBad := i.Item != "" && c.hasSummary && (c.collectionFailed ||
		!within(now, c.last, e.started, c.MaxAge))
	i.Suppression.CollectionSince = since(false, summaryBad, old.CollectionSince, now)
	i.Suppression.Collection = ""
	if summaryBad {
		i.Suppression.Collection = c.Route
	}
	i.Suppression.MaintenanceSince = e.maintenance(c, now)
	i.Suppression.MuteSince = since(false, e.muted(c, i.Item, now), old.MuteSince, now)
	if i.Suppression != old {
		e.mark(i)
	}
}

func (e *Engine) suppressionGate(c *collectionState, i *Incident, now time.Time) string {
	if i.CappedBy != "" {
		return ""
	}
	gate := e.blocked(c, now)
	if gate == "" && i.delivered().Level == none {
		for _, name := range c.DependsOn {
			if g := e.gates[name]; g != nil && i.sampleStarted().Before(g.state.Since) {
				gate = name
				break
			}
		}
	}
	return gate
}

func (i *Incident) selfTest() bool {
	return i.Collection == SelfTestCollection && i.Item == SelfTestItem
}

func since(changed, active bool, previous, now time.Time) time.Time {
	switch {
	case !active:
		return time.Time{}
	case changed || previous.IsZero():
		return now
	default:
		return previous
	}
}

func (e *Engine) muted(c *collectionState, item string, now time.Time) bool {
	return slices.ContainsFunc(e.mutes, func(m config.Mute) bool {
		return m.Until.After(now) &&
			config.Match(m.Item, (Key{Collection: c.Route, Item: item}).String())
	})
}

func (e *Engine) maintenance(c *collectionState, now time.Time) time.Time {
	var active time.Time
	for _, w := range e.cfg.Maintenance {
		match := func(pattern string) bool {
			return config.Match(pattern, c.Route) || c.Scope != "" && config.Match(pattern, c.Scope)
		}
		if len(w.Scope) > 0 && !slices.ContainsFunc(w.Scope, match) {
			continue
		}
		start := maintenanceStart(w, now)
		if !start.IsZero() && (active.IsZero() || start.Before(active)) {
			active = start
		}
	}
	return active
}

func (e *Engine) logUnmatchedPatterns(ctx context.Context) {
	for _, pattern := range slices.Sorted(maps.Keys(e.cfg.Modes)) {
		matched := false
		for _, c := range e.collections {
			if c.BuiltIn {
				matched = c.Route != SelfTestCollection && pattern == c.Route
			} else {
				matched = config.Match(pattern, c.Route) ||
					c.Scope != "" && config.Match(pattern, c.Scope)
			}
			if matched {
				break
			}
		}
		if !matched {
			e.logger.InfoContext(
				ctx,
				"Alert mode matches no scope",
				slog.String("pattern", pattern),
			)
		}
	}
	unmatched := make(map[string]bool)
	for _, m := range e.mutes {
		if !e.matchesItem(m.Item) {
			unmatched[m.Item] = true
		}
	}
	for _, pattern := range slices.Sorted(maps.Keys(unmatched)) {
		e.logger.InfoContext(
			ctx,
			"Alert mute matches no registered item",
			slog.String("pattern", pattern),
		)
	}
}

func (e *Engine) matchesItem(pattern string) bool {
	for _, c := range e.collections {
		if c.Route == SelfTestCollection {
			continue
		}
		if config.Match(pattern, c.Route) {
			return true
		}
		for item := range c.items {
			if config.Match(pattern, (Key{Collection: c.Route, Item: item}).String()) {
				return true
			}
		}
	}
	return false
}

func (i *Incident) sampleStarted() time.Time {
	if i.sampleStart.IsZero() {
		return i.Last
	}
	return i.sampleStart
}

func maintenanceStart(w config.Maintenance, now time.Time) time.Time {
	minute, _ := config.MinuteOfDay(w.Start)
	utc := now.UTC()
	start := time.Date(utc.Year(), utc.Month(), utc.Day(), 0, minute, 0, 0, time.UTC)
	if start.After(now) {
		start = start.AddDate(0, 0, -1)
	}
	if now.Before(start.Add(time.Duration(w.Minutes)*time.Minute)) &&
		slices.ContainsFunc(w.Weekdays, func(day string) bool {
			d, _ := config.Weekday(day)
			return start.Weekday() == d
		}) {
		return start
	}
	return time.Time{}
}
