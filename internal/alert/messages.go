package alert

import (
	"cmp"
	"context"
	"log/slog"
	"slices"
	"time"

	"github.com/zekihan/argus/internal/config"
	"github.com/zekihan/argus/internal/notify/telegram"
	"github.com/zekihan/argus/internal/result"
	"github.com/zekihan/argus/internal/store"
)

const (
	kindFiring       = "firing"
	kindUpdate       = "update"
	kindEscalation   = "escalation"
	kindReminder     = "reminder"
	kindResolved     = "resolved"
	kindDeescalation = "deescalation"
)

type message struct {
	i       *Incident
	kind    string
	next    Delivery
	quiet   bool
	blocked int
}

func (i *Incident) notification(d Delivery, now time.Time) (message, bool) {
	if !i.fresh || d.Done {
		return message{}, false
	}
	if i.State == closed && d.Level != none {
		return message{
			i: i, kind: kindResolved, quiet: d.Level != page,
			next: Delivery{At: now, Done: true},
		}, true
	}
	if !i.deliverable() {
		return message{}, false
	}
	m := message{
		i: i, next: Delivery{Level: i.Level, At: now, Items: slices.Clone(i.Items)},
		quiet: i.Level != page,
	}
	switch {
	case d.Level == none:
		m.kind = kindFiring
	case i.Level > d.Level:
		m.kind = kindEscalation
	case i.Level < d.Level:
		m.kind, m.quiet = kindDeescalation, d.Level != page
	case i.Item == "" && addsItems(i.Items, d.Items):
		m.kind, m.quiet = kindUpdate, true
	case !d.Error && i.Reminder > 0 && now.Sub(d.At) >= i.Reminder:
		m.kind = kindReminder
	default:
		return message{}, false
	}
	return m, true
}

func (i *Incident) deliverable() bool {
	return i.State == firing && i.Level != none && !i.Suppression.active()
}

func (i *Incident) delivered() Delivery {
	if i.Mode == config.ModeShadow {
		return i.Shadow
	}
	return i.Real
}

func addsItems(current, delivered []string) bool {
	return slices.ContainsFunc(current, func(item string) bool {
		return !slices.Contains(delivered, item)
	})
}

func (e *Engine) candidates(
	mode string, now time.Time, skip func(*Incident) bool,
) []message {
	var messages []message
	for _, i := range e.incidents {
		if i.Mode != mode || skip != nil && skip(i) {
			continue
		}
		if m, send := i.notification(i.delivered(), now); send {
			m.blocked = e.countBlocked(i)
			messages = append(messages, m)
		}
	}
	slices.SortFunc(messages, func(a, b message) int {
		if route := cmp.Compare(a.i.Collection, b.i.Collection); route != 0 {
			return route
		}
		if item := cmp.Compare(a.i.Item, b.i.Item); item != 0 {
			return item
		}
		return a.i.Started.Compare(b.i.Started)
	})
	return messages
}

func (e *Engine) countBlocked(i *Incident) int {
	c := e.collections[i.Collection]
	if c == nil || c.Gate == "" {
		return 0
	}
	var count int
	for _, other := range e.collections {
		if !slices.Contains(other.DependsOn, c.Gate) {
			continue
		}
		for _, s := range other.subjects {
			if s.current != nil && len(s.current.Windows) > 0 && s.current.CappedBy == "" {
				count++
			}
		}
	}
	return count
}

func batchDue(start *time.Time, count int, now time.Time, wait time.Duration) bool {
	if count == 0 {
		*start = time.Time{}
		return false
	}
	if start.IsZero() {
		*start = now
	}
	if now.Sub(*start) < wait {
		return false
	}
	*start = time.Time{}
	return true
}

func (e *Engine) shadow(ctx context.Context, now time.Time) {
	messages := e.candidates(config.ModeShadow, now, nil)
	if !batchDue(&e.shadowSince, len(messages), now, e.cfg.GroupWait()) {
		return
	}
	for _, group := range groupMessages(messages) {
		for _, part := range e.render(group, now) {
			e.shadowNotices = append(e.shadowNotices, store.Notification{
				At: now, Kind: group[0].kind, Outcome: config.ModeShadow,
				Text: part.Text, IncidentIDs: part.IncidentIDs,
			})
			e.logNotification(ctx, group[0].kind, config.ModeShadow, part.IncidentIDs)
		}
	}
	for _, m := range messages {
		m.i.Shadow = m.next
		e.mark(m.i)
	}
}

func groupMessages(messages []message) [][]message {
	var loud, silent []message
	for _, m := range messages {
		if m.quiet {
			silent = append(silent, m)
		} else {
			loud = append(loud, m)
		}
	}
	var groups [][]message
	if len(loud) != 0 {
		groups = append(groups, loud)
	}
	if len(silent) != 0 {
		groups = append(groups, silent)
	}
	return groups
}

func (e *Engine) render(messages []message, now time.Time) []telegram.Part {
	batch := telegram.Batch{Cluster: e.cfg.Source, StatusURL: e.cfg.StatusURL, At: now}
	for _, m := range messages {
		switch m.kind {
		case kindResolved, kindDeescalation:
			subject := result.SafeName(m.i.String())
			elapsed := m.i.Closed.Sub(m.i.Started)
			if m.kind == kindDeescalation {
				subject += " (page-level failures)"
				elapsed = now.Sub(m.i.Started)
			} else if m.i.Reason == "removed" {
				subject += " (removed)"
			}
			batch.Resolved = append(batch.Resolved,
				telegram.ResolvedIncident{ID: m.i.ID, Subject: subject, Elapsed: elapsed})
		default:
			batch.Firing = append(batch.Firing, m.firing())
		}
	}
	return telegram.Render(batch)
}

func (m message) firing() telegram.FiringIncident {
	i := m.i
	f := telegram.FiringIncident{
		ID: i.ID, Subject: result.SafeName(i.String()), Since: i.Started,
		DependentsSuppressed: m.blocked,
	}
	for _, failed := range i.Failures {
		f.Failures = append(f.Failures, telegram.Failure{
			Dimension: failed.Dimension, Reason: failed.Reason, Items: failed.Items,
		})
	}
	if i.CappedBy != "" {
		f.Subject += " (behind " + i.CappedBy + ")"
	}
	return f
}

func (e *Engine) logNotification(ctx context.Context, kind, outcome string, ids []int64) {
	e.logger.InfoContext(ctx, "Alert notification",
		slog.String("transition", kind),
		slog.String("outcome", outcome),
		slog.Any("incidentIds", ids),
	)
}
