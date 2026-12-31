package alert

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/zekihan/argus/internal/config"
	"github.com/zekihan/argus/internal/notify/telegram"
	"github.com/zekihan/argus/internal/result"
	"github.com/zekihan/argus/internal/store"
)

const (
	kindBatch     = "batch"
	kindCollapsed = "collapsed"
	kindOverflow  = "overflow"
	kindPromotion = "promotion"
	outboxPoll    = time.Second
)

type Notifier interface {
	Send(ctx context.Context, part telegram.Part, quiet bool) telegram.Outcome
	CheckChat(ctx context.Context) telegram.Outcome
	Fingerprint(key []byte) (string, telegram.Code)
	Health() telegram.Health
}

type delivery struct {
	bot      Notifier
	version  string
	enabled  bool
	chatWake chan struct{}

	parts       map[int64]*queuedPart
	pending     map[int64]int64
	references  map[int64]int
	outboxReady bool
	nextID      int64
	inFlight    int64
	dirty       map[int64]bool
	removed     map[int64]bool
	notices     []store.Notification
	realSince   time.Time
	nextTry     time.Time
	attempts    int

	promotion promotion
	tests     testMessages
	health    notifierHealth
}

type queuedPart struct {
	store.OutboxPart

	Effects []effect
}

type effect struct {
	ID        int64    `json:"id"`
	Kind      string   `json:"kind"`
	Next      Delivery `json:"next"`
	Line      string   `json:"line,omitempty"`
	Promotion bool     `json:"promotion,omitempty"`
}

func (e *Engine) StartDelivery(ctx context.Context, bot Notifier, version string) {
	d := &delivery{
		bot: bot, version: version, parts: make(map[int64]*queuedPart),
		pending: make(map[int64]int64), dirty: make(map[int64]bool),
		removed: make(map[int64]bool), chatWake: make(chan struct{}, 1),
		references: make(map[int64]int), enabled: e.alertingEnabled(),
	}
	e.delivery = d
	if !d.enabled {
		return
	}
	d.tests.restore(e.meta)
	d.health.restore(e.meta)
	e.loadDeliveryOutbox(ctx)
	e.beginPromotion(ctx)
}

func (e *Engine) loadDeliveryOutbox(ctx context.Context) {
	d := e.delivery
	if e.db != nil {
		rows, err := e.db.Outbox(ctx)
		if err == nil {
			err = e.restoreOutboxReferences(ctx)
		}
		if err != nil {
			if !d.health.outboxUnavailable {
				e.logger.WarnContext(
					ctx,
					"Alert outbox read failed",
					slog.String("code", outboxUnavailable),
				)
			}
			d.health.outboxUnavailable = true
			return
		}
		for _, row := range rows {
			e.restorePart(ctx, row)
		}
	}
	d.outboxReady, d.health.outboxUnavailable = true, false
}

// RunDelivery sends one part at a time. Samples can complete while a network
// call is in flight and are reconciled against the acknowledged outcome.
func (e *Engine) RunDelivery(ctx context.Context) {
	if e.delivery == nil || !e.delivery.enabled {
		return
	}
	tick := time.NewTicker(outboxPoll)
	defer tick.Stop()
	for ctx.Err() == nil {
		e.checkCredentials()
		e.drainOutbox(ctx)
		select {
		case <-ctx.Done():
		case <-tick.C:
		}
	}
}

func (e *Engine) drainOutbox(ctx context.Context) {
	for ctx.Err() == nil {
		if !e.sendOne(ctx, e.now()) {
			return
		}
	}
}

func (e *Engine) restorePart(ctx context.Context, row store.OutboxPart) {
	d := e.delivery
	p := &queuedPart{OutboxPart: row}
	if row.InvalidIncidentIDs {
		e.logger.WarnContext(ctx, "Alert outbox incident IDs unavailable",
			slog.String("code", "invalid_outbox_incident_ids"),
			slog.Int64("partId", row.ID))
	} else if err := json.Unmarshal(row.Effects, &p.Effects); err != nil {
		p.Effects = nil
		e.logger.WarnContext(ctx, "Alert outbox effects unavailable",
			slog.String("code", "invalid_outbox_effects"),
			slog.Int64("partId", row.ID))
	}
	d.nextID = max(d.nextID, row.ID)
	d.add(p)
}

func (d *delivery) add(p *queuedPart) {
	d.parts[p.ID] = p
	for _, id := range p.IncidentIDs {
		d.references[id]++
	}
	for _, f := range p.Effects {
		d.pending[f.ID] = p.ID
	}
}

func (d *delivery) put(
	part telegram.Part, effects []effect, kind string, quiet bool, at time.Time,
) {
	d.nextID = max(d.nextID+1, at.UnixNano())
	id := d.nextID
	row := store.OutboxPart{
		ID: id, Text: part.Text, Kind: kind, Quiet: quiet, CreatedAt: at,
		IncidentIDs: part.IncidentIDs,
	}
	d.add(&queuedPart{OutboxPart: row, Effects: effects})
	d.dirty[id] = true
}

func (d *delivery) remove(p *queuedPart) {
	for _, id := range p.IncidentIDs {
		d.references[id]--
		if d.references[id] == 0 {
			delete(d.references, id)
		}
	}
	for _, f := range p.Effects {
		if d.pending[f.ID] == p.ID {
			delete(d.pending, f.ID)
		}
	}
	delete(d.parts, p.ID)
	delete(d.dirty, p.ID)
	d.removed[p.ID] = true
}

func (d *delivery) ordered() []*queuedPart {
	parts := slices.Collect(maps.Values(d.parts))
	slices.SortFunc(parts, func(a, b *queuedPart) int {
		if order := a.CreatedAt.Compare(b.CreatedAt); order != 0 {
			return order
		}
		return cmp.Compare(a.ID, b.ID)
	})
	return parts
}

func (d *delivery) collectWrites(update *store.AlertWrite) {
	update.Remove = slices.Sorted(maps.Keys(d.removed))
	for _, id := range slices.Sorted(maps.Keys(d.dirty)) {
		p := d.parts[id]
		data, err := json.Marshal(p.Effects)
		if err != nil {
			panic("invalid internal outbox effects")
		}
		row := p.OutboxPart
		row.Effects = data
		update.Enqueue = append(update.Enqueue, row)
	}
	update.Notifications = append(update.Notifications, d.notices...)
}

func (d *delivery) clearWrites() {
	clear(d.removed)
	clear(d.dirty)
	d.notices = nil
}

func (e *Engine) stageDelivery(ctx context.Context, now time.Time) {
	d := e.delivery
	if !d.enabled || !d.outboxReady {
		return
	}
	e.stageTestMessages(now)
	e.stagePromotion(ctx, now)
	for _, part := range d.ordered() {
		e.reconcilePart(part, now)
	}
	messages := e.candidates(config.ModeOn, now, func(i *Incident) bool {
		return d.references[i.ID] != 0 || d.promotion.targets[i.ID]
	})
	if batchDue(&d.realSince, len(messages), now, e.cfg.GroupWait()) {
		for _, group := range groupMessages(messages) {
			e.stageGroup(group, now)
		}
	}
	e.boundOutbox()
}

func (e *Engine) stageGroup(messages []message, now time.Time) {
	lines := e.messageBatch(messages, now).Lines()
	effects := make(map[int64]effect, len(messages))
	for _, m := range messages {
		effects[m.i.ID] = effect{ID: m.i.ID, Kind: m.kind, Next: m.next}
		e.mark(m.i)
	}
	e.putLines(lines, effects, groupKind(messages), messages[0].quiet, now)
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

func groupKind(messages []message) string {
	first := messages[0].kind
	if !slices.ContainsFunc(messages, func(m message) bool { return m.kind != first }) {
		return first
	}
	if !slices.ContainsFunc(messages, func(m message) bool { return !lowPriority(m.kind) }) {
		return kindUpdate
	}
	return kindBatch
}

func (e *Engine) putLines(
	lines []telegram.Line, effects map[int64]effect, kind string, quiet bool, at time.Time,
) {
	for _, line := range lines {
		for _, id := range line.IncidentIDs {
			if f, ok := effects[id]; ok {
				f.Line = line.Text
				effects[id] = f
			}
		}
	}
	for _, part := range telegram.Split(lines) {
		next := make([]effect, 0, len(part.IncidentIDs))
		for _, id := range part.IncidentIDs {
			if f, ok := effects[id]; ok {
				next = append(next, f)
			}
		}
		e.delivery.put(part, next, kind, quiet, at)
	}
}

func (e *Engine) reconcilePart(p *queuedPart, now time.Time) {
	d := e.delivery
	if p.ID == d.inFlight || len(p.Effects) == 0 {
		return
	}
	var changed bool
	effects := make(map[int64]effect, len(p.Effects))
	for _, f := range p.Effects {
		f, keep, updated := e.reconcileEffect(f, now)
		changed = changed || updated
		if keep {
			effects[f.ID] = f
		}
	}
	if !changed {
		return
	}
	d.remove(p)
	lines := p.rebuildLines(effects)
	if len(lines) == 0 {
		return
	}
	kind := p.Kind
	if len(effects) == 1 && kind != kindOverflow && kind != kindPromotion {
		for _, f := range effects {
			kind = f.Kind
		}
	}
	e.putLines(lines, effects, kind, p.Quiet, p.CreatedAt)
}

func (e *Engine) reconcileEffect(f effect, now time.Time) (effect, bool, bool) {
	i := e.incidents[f.ID]
	if i == nil {
		return f, false, true
	}
	if i.Mode != config.ModeOn {
		e.mark(i)
		return f, false, true
	}
	if f.Next.Level == none {
		// Resolutions and already collapsed intervals survive suppression.
		return f, true, false
	}
	if i.State == closed {
		if i.Real.Level == none && e.reportDowntime(i) {
			return collapse(i, f, now), true, true
		}
	} else {
		// A retry can be claimed between evaluation ticks.
		e.updateSuppression(i, now)
		if !i.Suppression.active() && i.stillDue(f, now) {
			return f, true, false
		}
	}
	// Release the reference without acknowledging it. The normal batching
	// path can then queue the current transition, including a resolution.
	e.mark(i)
	return f, false, true
}

func (e *Engine) reportDowntime(i *Incident) bool {
	c := e.collections[i.Collection]
	return c == nil || i.deliveryTest() ||
		(e.maintenance(c, i.Closed).IsZero() && !e.muted(c, i.Item, i.Closed))
}

func (i *Incident) stillDue(f effect, now time.Time) bool {
	// Preserve crash replay before a fresh sample and undelivered firings
	// that may still need to collapse into a downtime interval.
	if !i.fresh || i.Real.Level == none {
		return true
	}
	m, send := i.notification(i.Real, now)
	return send && (f.Kind == m.kind || f.Kind == kindOverflow) &&
		f.Next.Level == m.next.Level && slices.Equal(f.Next.Items, m.next.Items)
}

func collapse(i *Incident, f effect, now time.Time) effect {
	f.Kind = kindCollapsed
	f.Next = Delivery{At: now, Done: true}
	f.Line = fmt.Sprintf("%s: down %s–%s UTC (%s)", result.SafeName(i.String()),
		i.Started.UTC().Format("15:04"), i.Closed.UTC().Format("15:04"),
		result.Duration(i.Closed.Sub(i.Started).Seconds()))
	return f
}

func (e *Engine) withStatus(lines []telegram.Line) []telegram.Line {
	if e.cfg.StatusURL != "" {
		return append(lines, telegram.Line{Text: e.cfg.StatusURL})
	}
	return lines
}

func lowPriority(kind string) bool { return kind == kindUpdate || kind == kindReminder }

func (e *Engine) boundOutbox() {
	d := e.delivery
	excess := len(d.parts) - store.MaxOutboxRows
	if excess <= 0 {
		return
	}
	parts := d.ordered()
	slices.SortStableFunc(parts, func(a, b *queuedPart) int {
		return cmp.Compare(priority(a), priority(b))
	})
	var chosen []*queuedPart
	for _, part := range parts {
		if part.ID != d.inFlight {
			chosen = append(chosen, part)
		}
		if len(chosen) > excess {
			break
		}
	}
	e.summarizeOverflow(chosen)
}

func priority(part *queuedPart) int {
	switch {
	case lowPriority(part.Kind):
		return 0
	case len(part.Effects) != 0:
		return 1
	default:
		return 2
	}
}

func (e *Engine) summarizeOverflow(parts []*queuedPart) {
	d := e.delivery
	at, quiet := parts[0].CreatedAt, true
	var effects []effect
	var ids []int64
	for _, p := range parts {
		at, quiet = oldest(at, p.CreatedAt), quiet && p.Quiet
		effects = append(effects, p.Effects...)
		ids = append(ids, p.IncidentIDs...)
		d.remove(p)
	}
	for idx := range effects {
		effects[idx].Kind = kindOverflow
	}
	line := fmt.Sprintf(
		"Argus: %d undelivered parts covering %d incidents",
		len(parts),
		len(effects),
	)
	text := telegram.Split([]telegram.Line{{Text: line}})[0].Text
	d.put(telegram.Part{Text: text, IncidentIDs: ids}, effects, kindOverflow, quiet, at)
}

func oldest(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

func (e *Engine) sendOne(ctx context.Context, now time.Time) bool {
	part := e.claim(ctx, now)
	if part == nil {
		return false
	}
	outcome := e.delivery.bot.Send(ctx, telegram.Part{
		Text: part.Text, IncidentIDs: part.IncidentIDs,
	}, part.Quiet)
	e.finish(ctx, part, outcome, e.now())
	return true
}

func (e *Engine) claim(ctx context.Context, now time.Time) *queuedPart {
	e.mu.Lock()
	defer e.mu.Unlock()

	d := e.delivery
	if d == nil || !d.enabled || d.inFlight != 0 || now.Before(d.nextTry) {
		return nil
	}
	if !d.outboxReady {
		e.loadDeliveryOutbox(ctx)
		if !d.outboxReady {
			return nil
		}
	}
	for _, p := range d.ordered() {
		e.reconcilePart(p, now)
	}
	e.boundOutbox()
	e.persist(ctx)
	parts := d.ordered()
	if len(parts) == 0 {
		return nil
	}
	d.inFlight = parts[0].ID
	return parts[0]
}

func (e *Engine) finish(
	ctx context.Context, part *queuedPart, outcome telegram.Outcome, now time.Time,
) {
	e.mu.Lock()
	defer e.mu.Unlock()

	d := e.delivery
	d.inFlight = 0
	if ctx.Err() != nil && outcome.Code != telegram.OK {
		return
	}
	d.health.sent(outcome, now)
	if len(d.notices) == store.MaxOutboxRows {
		copy(d.notices, d.notices[1:])
		d.notices = d.notices[:store.MaxOutboxRows-1]
	}
	d.notices = append(d.notices, store.Notification{
		At: now, Kind: part.Kind, Outcome: string(outcome.Code),
		Text: part.Text, IncidentIDs: part.IncidentIDs,
	})
	e.logNotification(ctx, part.Kind, string(outcome.Code), part.IncidentIDs)
	if delay, retry := outcome.RetryDelay(d.attempts); retry {
		d.nextTry = now.Add(delay)
		d.attempts++
	} else {
		e.acknowledge(part, outcome, now)
	}
	e.persist(context.WithoutCancel(ctx))
}

func (e *Engine) acknowledge(part *queuedPart, outcome telegram.Outcome, now time.Time) {
	d := e.delivery
	d.nextTry, d.attempts = time.Time{}, 0
	d.remove(part)
	for _, id := range part.IncidentIDs {
		if i := e.incidents[id]; i != nil {
			e.mark(i)
		}
	}
	if outcome.Code == telegram.OK {
		e.modeWrites[store.LastSuccessfulSend] = now.UTC().Format(time.RFC3339Nano)
	}
	for _, f := range part.Effects {
		if i := e.incidents[f.ID]; i != nil {
			if outcome.Code == telegram.OK || !f.Promotion {
				i.Real = f.Next
				i.Real.Error, i.Real.At = outcome.Code != telegram.OK, now
			}
			e.mark(i)
		}
	}
}
