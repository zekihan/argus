package alert

import (
	"context"
	"maps"
	"slices"
	"strconv"
	"time"

	"github.com/zekihan/argus/internal/config"
	"github.com/zekihan/argus/internal/notify/telegram"
	"github.com/zekihan/argus/internal/result"
	"github.com/zekihan/argus/internal/store"
)

const (
	promotionPrefix  = "alerting enabled, "
	deliveryTestItem = "delivery-test"
	promotionWait    = 120 * time.Second
	deliveryTestFor  = time.Minute
)

type promotion struct {
	scopes      map[string]string
	targets     map[int64]bool
	generations map[string]uint64
	deadline    time.Time
}

func (e *Engine) beginPromotion(ctx context.Context) {
	p := promotion{
		scopes: make(map[string]string), targets: make(map[int64]bool),
		generations: make(map[string]uint64),
		deadline:    e.started.Add(promotionWait),
	}
	for _, c := range e.collections {
		key := store.AlertModePrefix + c.Route
		if c.mode == config.ModeOn && e.meta[key] == config.ModeShadow {
			p.scopes[c.Route] = key
			delete(e.modeWrites, key)
		}
	}
	if len(p.scopes) == 0 {
		return
	}
	producers := make(map[string]bool)
	for id, i := range e.incidents {
		if p.scopes[i.Collection] == "" || i.State != firing || i.deliveryTest() {
			continue
		}
		p.targets[id] = true
		c := e.subjectCollection(i.Key)
		producers[c.Producer] = true
		for _, name := range c.DependsOn {
			if g := e.gates[name]; g != nil {
				p.generations[name] = g.state.Generation
				for _, member := range g.members {
					producers[e.subjectCollection(member).Producer] = true
				}
			}
		}
	}
	delete(producers, "")
	if e.queue != nil {
		e.queue(slices.Sorted(maps.Keys(producers))...)
	}
	e.delivery.promotion = p
	e.startDeliveryTest(ctx)
}

func (e *Engine) startDeliveryTest(ctx context.Context) {
	c := e.collections[SelfTestCollection]
	s := c.subject(deliveryTestItem)
	i := e.newIncident(s, c, e.started)
	i.Mode, i.Level, i.Last = config.ModeOn, page, e.started
	i.Failures = []Failure{{Dimension: "delivery", Reason: "test"}}
	e.transition(ctx, i, firing, "test", e.started)
	e.mark(i)
}

func (i *Incident) deliveryTest() bool {
	return i.Collection == SelfTestCollection && i.Item == deliveryTestItem
}

func (e *Engine) stagePromotion(ctx context.Context, now time.Time) {
	for _, i := range e.incidents {
		e.stageDeliveryTest(ctx, i, now)
	}
	p := e.delivery.promotion
	if len(p.scopes) == 0 || (now.Before(p.deadline) && !e.promotionReady(p)) {
		return
	}
	e.enqueuePromotion(p, now)
	for _, key := range p.scopes {
		e.modeWrites[key] = config.ModeOn
	}
	e.delivery.promotion = promotion{}
}

func (e *Engine) stageDeliveryTest(ctx context.Context, i *Incident, now time.Time) {
	if !i.deliveryTest() {
		return
	}
	if i.State == firing && now.Sub(i.Started) >= deliveryTestFor {
		e.close(ctx, nil, i, now, "healthy")
	}
	if e.delivery.pending[i.ID] == 0 {
		if m, send := i.notification(i.Real, now); send {
			e.stageGroup([]message{m}, now)
		}
	}
}

func (e *Engine) promotionReady(p promotion) bool {
	for id := range p.targets {
		if i := e.incidents[id]; i != nil && !e.promotionSampled(i) {
			return false
		}
	}
	return true
}

func (e *Engine) promotionSampled(i *Incident) bool {
	if !i.fresh {
		return false
	}
	if i.State != firing {
		return true
	}
	for _, name := range e.subjectCollection(i.Key).DependsOn {
		g := e.gates[name]
		if g == nil || !g.ready || i.sampleStarted().Before(g.state.Since) {
			return false
		}
	}
	return true
}

func (e *Engine) promotionKeepsMaturity(c *collectionState, i *Incident) bool {
	if e.delivery == nil || !e.delivery.promotion.targets[i.ID] {
		return false
	}
	for _, name := range c.DependsOn {
		g := e.gates[name]
		if g == nil || (g.ready && !g.state.Healthy) ||
			g.state.Generation != e.delivery.promotion.generations[name] {
			return false
		}
	}
	return true
}

func (e *Engine) enqueuePromotion(p promotion, now time.Time) {
	var unknown []telegram.Line
	var items []message
	targets := make([]*Incident, 0, len(p.targets))
	for id := range p.targets {
		if i := e.incidents[id]; i != nil && i.State == firing && i.Real.Level == none {
			targets = append(targets, i)
		}
	}
	slices.SortFunc(targets, func(a, b *Incident) int {
		return a.compare(b)
	})
	for _, i := range targets {
		if !e.promotionSampled(i) {
			unknown = append(
				unknown,
				telegram.Line{Text: result.SafeName(i.String()) + ": unknown"},
			)
			continue
		}
		if m, ok := i.notification(i.Real, now); ok && m.kind == kindFiring {
			m.blocked = e.countBlocked(i)
			items = append(items, m)
		}
	}
	e.putPromotion(items, unknown, now)
}

func (e *Engine) putPromotion(items []message, unknown []telegram.Line, now time.Time) {
	lines := []telegram.Line{{Text: promotionTitle(len(items), len(unknown), e.cfg.Source)}}
	effects := make(map[int64]effect, len(items))
	batch := telegram.Batch{At: now}
	for _, m := range items {
		batch.Firing = append(batch.Firing, m.firing())
		effects[m.i.ID] = effect{ID: m.i.ID, Kind: kindPromotion, Next: m.next, Promotion: true}
		e.mark(m.i)
	}
	for _, line := range batch.Lines() {
		if len(line.IncidentIDs) != 0 {
			lines = append(lines, line)
		}
	}
	lines = append(lines, unknown...)
	e.putLines(e.withStatus(lines), effects, kindPromotion, false, now)
}

func promotionTitle(firingCount, unknownCount int, source string) string {
	title := promotionPrefix + strconv.Itoa(firingCount) + " incidents firing"
	if unknownCount != 0 {
		title += ", " + strconv.Itoa(unknownCount) + " unknown"
	}
	if source != "" {
		title += " · " + source
	}
	return title
}
