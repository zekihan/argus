package alert

import (
	"cmp"
	"context"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/zekihan/argus/internal/config"
	"github.com/zekihan/argus/internal/notify/telegram"
	"github.com/zekihan/argus/internal/result"
	"github.com/zekihan/argus/internal/store"
)

const (
	maxShadowNotices = store.MaxOutboxRows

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
	slices.SortFunc(messages, func(a, b message) int { return a.i.compare(b.i) })
	return messages
}

func (i *Incident) compare(other *Incident) int {
	if route := cmp.Compare(i.Collection, other.Collection); route != 0 {
		return route
	}
	if item := cmp.Compare(i.Item, other.Item); item != 0 {
		return item
	}
	if age := i.Started.Compare(other.Started); age != 0 {
		return age
	}
	return cmp.Compare(i.ID, other.ID)
}

func (e *Engine) countBlocked(i *Incident) int {
	c := e.collections[i.Collection]
	if c == nil {
		return 0
	}
	gate := c.forItem(i.Item).Gate
	if gate == "" {
		return 0
	}
	var count int
	for _, other := range e.collections {
		for name, s := range other.subjects {
			if s.current != nil && len(s.current.Windows) > 0 && s.current.CappedBy == "" &&
				slices.Contains(other.forItem(name).DependsOn, gate) {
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
	byKind := make(map[string][]message)
	for _, m := range messages {
		byKind[m.kind] = append(byKind[m.kind], m)
	}
	for _, kind := range slices.Sorted(maps.Keys(byKind)) {
		for _, part := range e.render(byKind[kind], now) {
			if len(e.shadowNotices) == maxShadowNotices {
				copy(e.shadowNotices, e.shadowNotices[1:])
				e.shadowNotices = e.shadowNotices[:maxShadowNotices-1]
			}
			e.shadowNotices = append(e.shadowNotices, store.Notification{
				At: now, Kind: kind, Outcome: config.ModeShadow,
				Text: part.Text, IncidentIDs: part.IncidentIDs,
			})
			e.logNotification(ctx, kind, config.ModeShadow, part.IncidentIDs)
		}
	}
	for _, m := range messages {
		m.i.Shadow = m.next
		e.mark(m.i)
	}
}

func (e *Engine) render(messages []message, now time.Time) []telegram.Part {
	return telegram.Render(e.messageBatch(messages, now))
}

func (e *Engine) messageBatch(messages []message, now time.Time) telegram.Batch {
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
			batch.Resolved = append(
				batch.Resolved,
				telegram.ResolvedIncident{
					ID:      m.i.ID,
					Subject: subject,
					Elapsed: elapsed,
					Since:   m.i.Started,
				},
			)
		default:
			batch.Firing = append(batch.Firing, m.firing())
			if url := e.runbook(
				m.i.Collection,
			); url != "" &&
				!slices.Contains(batch.Runbooks, url) {
				batch.Runbooks = append(batch.Runbooks, url)
			}
		}
	}
	return batch
}

// runbook links the section named after the collection route, with dashes for
// slashes: probes/core is #probes-core.
func (e *Engine) runbook(collection string) string {
	if e.cfg.RunbookURL == "" {
		return ""
	}
	return e.cfg.RunbookURL + "#" + strings.ReplaceAll(collection, "/", "-")
}

func (m message) firing() telegram.FiringIncident {
	i := m.i
	f := telegram.FiringIncident{
		ID: i.ID, Subject: result.SafeName(i.String()), Since: i.Started,
		DependentsSuppressed: m.blocked,
	}
	f.Failures = renderFailures(i.Failures)
	if i.CappedBy != "" {
		f.Subject += " (behind " + i.CappedBy + ")"
	}
	return f
}

func renderFailures(failures []Failure) []telegram.Failure {
	type dimensionReason struct {
		dimension string
		reason    string
	}
	positions := make(map[dimensionReason]int)
	var merged []telegram.Failure
	for _, failure := range failures {
		key := dimensionReason{failure.Dimension, failure.Reason}
		index, present := positions[key]
		if !present {
			index = len(merged)
			positions[key] = index
			merged = append(merged, telegram.Failure{Dimension: key.dimension, Reason: key.reason})
		}
		for _, item := range failure.Items {
			merged[index].Items = append(merged[index].Items, result.SafeName(item))
		}
	}
	return merged
}

func (e *Engine) logNotification(ctx context.Context, kind, outcome string, ids []int64) {
	e.logger.InfoContext(ctx, "Alert notification",
		slog.String("transition", kind),
		slog.String("outcome", outcome),
		slog.Any("incidentIds", ids),
	)
}
