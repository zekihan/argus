package alert

import (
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
	if c == nil || i.State == closed {
		return
	}
	old := i.Suppression
	gate := e.blocked(c, now)
	if gate == "" && i.delivered().Level == none {
		for _, name := range c.DependsOn {
			if g := e.gates[name]; g != nil && i.Last.Before(g.since) {
				gate = name
				break
			}
		}
	}
	if i.CappedBy != "" {
		gate = ""
	}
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
			return config.Match(pattern, c.Route) || config.Match(pattern, c.Scope)
		}
		if len(w.Scope) > 0 && !slices.ContainsFunc(w.Scope, match) {
			continue
		}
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
			}) &&
			(active.IsZero() || start.Before(active)) {
			active = start
		}
	}
	return active
}
