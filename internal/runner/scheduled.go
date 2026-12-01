package runner

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/zekihan/argus/internal/result"
	"github.com/zekihan/argus/internal/store"
)

// ScheduledItem describes an independently sampled member of a collection.
type ScheduledItem struct {
	Name   string
	MaxAge time.Duration
}

type scheduledCollection struct {
	mu        sync.RWMutex
	route     string
	singleton bool
	inventory []string
	items     map[string]*scheduledItem
}

type scheduledItem struct {
	maxAge   time.Duration
	item     result.Item
	observed time.Time
}

// AddScheduled registers a collection sampled by an external scheduler.
// The empty item name denotes a singleton.
func (r *Runner) AddScheduled(route string, specs []ScheduledItem) {
	c := &scheduledCollection{
		route:     route,
		singleton: len(specs) == 1 && specs[0].Name == "",
		inventory: make(
			[]string,
			0,
			len(specs),
		),
		items: make(map[string]*scheduledItem, len(specs)),
	}
	for _, spec := range specs {
		c.inventory = append(c.inventory, spec.Name)
		c.items[spec.Name] = &scheduledItem{maxAge: spec.MaxAge}
	}
	if r.scheduled == nil {
		r.scheduled = make(map[string]*scheduledCollection)
		r.scheduledSince = time.Now()
	}
	r.scheduled[route] = c
}

// PublishScheduled exposes one completed attempt and feeds the regular
// incident and history adapters without resampling the other group members.
func (r *Runner) PublishScheduled(
	ctx context.Context, route string, item result.Item, start, end time.Time,
) {
	c := r.scheduled[route]
	c.mu.Lock()
	state := c.items[item.Target]
	state.item, state.observed = item, end
	aggregate := c.aggregate(end)
	r.observeCollection(route, aggregate.Healthy)
	c.mu.Unlock()

	sample := store.Sample{
		Collection: route, Item: item.Target, StartedAt: start, EndedAt: end,
		ValidFor: state.maxAge, EveryAttempt: true, Latency: item.Latency, Timings: item.Timings,
	}
	setSampleResults(&sample, item.Results, result.OK, nil)
	batch := store.Batch{
		Producer: route, Owner: collectionOwner, Samples: []store.Sample{sample},
		Inventory: map[string][]string{route: c.inventory},
	}
	if r.sampleSink != nil {
		r.sampleSink(ctx, batch)
	}
	if r.store != nil {
		r.persistSamples(ctx, batch)
	}
}

func (r *Runner) lookupScheduled(path string, now time.Time) (int, any) {
	route, name, hasItem := strings.Cut(path, "/")
	if hasItem {
		group, target, grouped := strings.Cut(name, "/")
		route, name, hasItem = route+"/"+group, target, grouped
	}
	c := r.scheduled[route]
	if c == nil {
		return http.StatusNotFound, map[string]string{"reason": "unknown route"}
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if !hasItem {
		envelope := c.aggregate(now)
		return httpStatus(envelope.Healthy), envelope
	}
	state := c.items[name]
	if state == nil || c.singleton || name == "" {
		return http.StatusNotFound, map[string]string{"reason": "unknown item"}
	}
	collection := result.Collection{Route: route, Check: route}
	item := state.item
	item.Target = name
	envelope := collection.ItemEnvelope(item, state.status(now), state.observed, now)
	return httpStatus(envelope.Healthy), envelope
}

func (s *scheduledItem) status(now time.Time) string {
	if s.observed.IsZero() {
		return result.Pending
	}
	if now.Sub(s.observed) > s.maxAge || now.Sub(s.observed) < -time.Minute {
		return result.Reason("stale")
	}
	return result.OK
}

func (c *scheduledCollection) aggregate(now time.Time) result.Envelope {
	collection := result.Collection{Route: c.route, Check: c.route, Singleton: c.singleton}
	if c.singleton {
		state := c.items[""]
		collection.Results, collection.Values = state.item.Results, state.item.Values
		return collection.Aggregate(state.status(now), state.observed, now)
	}
	status := result.Pending
	var observed time.Time
	dimensions := map[string]bool{"sample": true}
	collection.Items = make([]result.Item, 0, len(c.items))
	for _, name := range c.inventory {
		state := c.items[name]
		item := state.item.Refined(now)
		item.Target = name
		item.Results["sample"] = state.status(now)
		for dimension := range item.Results {
			dimensions[dimension] = true
		}
		if state.observed.After(observed) {
			observed, status = state.observed, result.OK
		}
		collection.Items = append(collection.Items, item)
	}
	for dimension := range dimensions {
		collection.Dimensions = append(collection.Dimensions, dimension)
	}
	return collection.Aggregate(status, observed, now)
}

func (c *scheduledCollection) stalled(now, since time.Time) bool {
	for _, state := range c.items {
		latest := state.observed
		if latest.IsZero() {
			latest = since
		}
		if now.Sub(latest) > state.maxAge {
			return true
		}
	}
	return false
}
