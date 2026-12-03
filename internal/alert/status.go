package alert

import (
	"cmp"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/zekihan/argus/internal/result"
	"github.com/zekihan/argus/internal/store"
)

type StatusFailure struct {
	Dimension string    `json:"dimension"`
	Reason    string    `json:"reason"`
	Since     time.Time `json:"since"`
}

type ItemStatus struct {
	store.ItemKey

	Group         string          `json:"group"`
	Healthy       bool            `json:"healthy"`
	Failures      []StatusFailure `json:"failures,omitempty"`
	ObservedAt    time.Time       `json:"observedAt,omitzero"`
	Latency       *time.Duration  `json:"-"`
	BlockedBy     string          `json:"blockedBy,omitempty"`
	Muted         bool            `json:"muted,omitempty"`
	Maintenance   bool            `json:"maintenance,omitempty"`
	IncidentID    int64           `json:"incidentId,omitempty,string"`
	IncidentState string          `json:"incidentState"`
}

func (s *sampleState) record(sample store.Sample, maxAge time.Duration) {
	failures := make([]StatusFailure, 0, len(sample.Failures))
	for _, dimension := range slices.Sorted(maps.Keys(sample.Failures)) {
		reason := result.ReasonCode(sample.Failures[dimension])
		since := sample.EndedAt
		if sample.EndedAt.Sub(s.last) <= maxAge {
			for _, previous := range s.failures {
				if previous.Dimension == dimension && previous.Reason == reason {
					since = previous.Since
					break
				}
			}
		}
		failures = append(failures, StatusFailure{dimension, reason, since})
	}
	s.failures, s.started = failures, sample.StartedAt
	if sample.Latency != nil {
		s.latency = sample.Latency
	}
}

type ActiveMaintenance struct {
	Name     string
	StartsAt time.Time
	EndsAt   time.Time
}

type Status struct {
	Items       []ItemStatus
	Maintenance []ActiveMaintenance
	Truncated   bool
}

// Status snapshots monitored items and their suppression without running checks.
func (e *Engine) Status(now time.Time, limit int) Status {
	e.mu.Lock()
	defer e.mu.Unlock()

	out := Status{Items: []ItemStatus{}}
	for _, window := range e.cfg.Maintenance {
		if start := maintenanceStart(window, now); !start.IsZero() {
			out.Maintenance = append(out.Maintenance, ActiveMaintenance{
				window.Name, start, start.Add(time.Duration(window.Minutes) * time.Minute),
			})
		}
	}
	for _, route := range slices.Sorted(maps.Keys(e.collections)) {
		c := e.collections[route]
		for _, name := range slices.Sorted(maps.Keys(c.items)) {
			if route == SelfTestCollection || (name == "" && c.hasSummary) {
				continue
			}
			if len(out.Items) == limit {
				out.Truncated = true
				return out
			}
			out.Items = append(out.Items, e.itemStatus(c, name, now))
		}
	}
	return out
}

func (e *Engine) HasItem(key store.ItemKey) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.collectionForItem(key) != nil
}

func (e *Engine) ItemStatus(key store.ItemKey, now time.Time) (ItemStatus, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	c := e.collectionForItem(key)
	if c == nil {
		return ItemStatus{}, false
	}
	return e.itemStatus(c, key.Item, now), true
}

func (e *Engine) collectionForItem(key store.ItemKey) *collectionState {
	c := e.collections[key.Collection]
	if c == nil || key.Collection == SelfTestCollection || c.items[key.Item] == nil ||
		(key.Item == "" && c.hasSummary) {
		return nil
	}
	return c
}

// ResolveItemPath splits a decoded path at the longest matching collection route.
// The item may have been retired and exist only in the store.
func (e *Engine) ResolveItemPath(path string) (store.ItemKey, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	var key store.ItemKey
	for route := range e.collections {
		if route == SelfTestCollection || len(route) <= len(key.Collection) {
			continue
		}
		suffix, found := strings.CutPrefix(path, route)
		if found && (suffix == "" || strings.HasPrefix(suffix, "/")) {
			key = store.ItemKey{Collection: route, Item: strings.TrimPrefix(suffix, "/")}
		}
	}
	return key, key.Collection != ""
}

func (e *Engine) itemStatus(c *collectionState, name string, now time.Time) ItemStatus {
	state := c.items[name]
	item := c.forItem(name)
	key := store.ItemKey{Collection: c.Route, Item: name}
	row := ItemStatus{
		ItemKey: key,
		Group:   c.Scope, ObservedAt: state.last, Latency: state.latency,
		Failures: state.failures, IncidentState: "none",
		Muted: e.muted(c, name, now), Maintenance: !e.maintenance(c, now).IsZero(),
	}
	if row.Group == "" || c.ItemSettings != nil {
		row.Group = c.Route
	}
	switch {
	case state.last.IsZero():
		row.Failures = []StatusFailure{{collectionDimension, result.Pending, e.started}}
	case now.Sub(state.last) < -time.Minute:
		row.Failures = []StatusFailure{{collectionDimension, staleReason, now}}
	case now.Sub(state.last) > item.MaxAge:
		row.Failures = []StatusFailure{
			{collectionDimension, staleReason, state.last.Add(item.MaxAge)},
		}
	}
	row.Healthy = len(row.Failures) == 0
	i := currentIncident(c, name)
	if i != nil {
		row.IncidentID, row.IncidentState = i.ID, i.State
	}
	if i == nil || i.CappedBy == "" {
		row.BlockedBy = e.itemBlocked(item, state, now)
	}
	if row.BlockedBy == "" && name != "" && c.hasSummary &&
		(c.collectionFailed || !within(now, c.last, e.started, c.MaxAge)) {
		row.BlockedBy = c.Route
	}
	return row
}

func currentIncident(c *collectionState, name string) *Incident {
	if s := c.subjects[name]; s != nil && s.current != nil {
		return s.current
	}
	if s := c.subjects[""]; s != nil {
		return s.current
	}
	return nil
}

func (e *Engine) itemBlocked(c *collectionState, state *sampleState, now time.Time) string {
	if gate := e.blocked(c, now); gate != "" {
		return gate
	}
	for _, name := range c.DependsOn {
		if state.started.Before(e.gates[name].state.Since) {
			return name
		}
	}
	return ""
}

// IncidentView omits private engine bookkeeping and rendered notifications.
type IncidentView struct {
	Key `json:"key"`

	ID          int64       `json:"id,string"`
	State       string      `json:"state"`
	Mode        string      `json:"mode"`
	Reason      string      `json:"reason"`
	Started     time.Time   `json:"started"`
	Fired       time.Time   `json:"fired,omitzero"`
	Closed      time.Time   `json:"closed,omitzero"`
	Failures    []Failure   `json:"failures,omitempty"`
	Suppression Suppression `json:"suppression"`
	Real        Delivery    `json:"real"`
	Shadow      Delivery    `json:"shadow"`
	Queued      bool        `json:"queued,omitempty"`
}

func (i *Incident) View() IncidentView {
	return IncidentView{
		Key: i.Key, ID: i.ID, State: i.State, Mode: i.Mode, Reason: i.Reason,
		Started: i.Started, Fired: i.Fired, Closed: i.Closed, Failures: slices.Clone(i.Failures),
		Suppression: i.Suppression, Real: i.Real, Shadow: i.Shadow,
	}
}

type IncidentList struct {
	Open, Closing []IncidentView
	Truncated     bool
}

func (e *Engine) IncidentViews(now time.Time, limit int) IncidentList {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := IncidentList{Open: []IncidentView{}, Closing: []IncidentView{}}
	cutoff := now.UTC().AddDate(0, 0, -7)
	for _, i := range slices.SortedFunc(maps.Values(e.incidents), incidentOrder) {
		target := &out.Open
		if !i.Closed.IsZero() {
			if i.Closed.Before(cutoff) {
				continue
			}
			target = &out.Closing
		}
		if len(*target) < limit {
			*target = append(*target, e.incidentView(i))
		} else {
			out.Truncated = true
		}
	}
	return out
}

func incidentOrder(a, b *Incident) int {
	if order := b.Started.Compare(a.Started); order != 0 {
		return order
	}
	return cmp.Compare(b.ID, a.ID)
}

func (e *Engine) IncidentView(id int64) (IncidentView, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if i := e.incidents[id]; i != nil {
		return e.incidentView(i), true
	}
	return IncidentView{}, false
}

func (e *Engine) incidentView(i *Incident) IncidentView {
	view := i.View()
	view.Queued = e.delivery != nil && e.delivery.pending[i.ID] != 0
	return view
}
