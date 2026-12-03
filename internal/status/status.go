// Package status serves the shared read model for the API and status page.
package status

import (
	"context"
	"sync"
	"time"

	"github.com/zekihan/argus/internal/alert"
	"github.com/zekihan/argus/internal/store"
)

const (
	maxItems    = 2000
	cacheTTL    = 15 * time.Second
	window      = 7 * 24 * time.Hour
	readTimeout = 3 * time.Second
)

type Source struct {
	engine *alert.Engine
	store  *store.Store

	mu       sync.Mutex
	cached   Snapshot
	cachedAt time.Time
}

func New(engine *alert.Engine, db *store.Store) *Source {
	return &Source{engine: engine, store: db}
}

type Row struct {
	alert.ItemStatus

	LastLatencyMS   *float64   `json:"lastLatencyMs"`
	Uptime          *float64   `json:"uptime"`
	ObservedSeconds float64    `json:"observedSeconds"`
	LastFailureAt   *time.Time `json:"lastFailureAt"`
	Failures24h     int        `json:"failures24h"`
	Days            [7]Day     `json:"-"`
}

type Day struct {
	ObservedSeconds float64
	HealthySeconds  float64
}

type Summary struct {
	AsOf             time.Time `json:"asOf"`
	Items            []Row     `json:"items"`
	HistoryAvailable bool      `json:"historyAvailable"`
	Truncated        bool      `json:"truncated,omitempty"`
}

type Snapshot struct {
	Summary

	Maintenance []alert.ActiveMaintenance
}

// Snapshot reuses the same immutable summary for API polls and page renders.
func (s *Source) Snapshot(ctx context.Context, now time.Time) Snapshot {
	return s.snapshot(ctx, now, false)
}

// Refresh reads the current check state and replaces the shared snapshot.
func (s *Source) Refresh(ctx context.Context, now time.Time) Snapshot {
	return s.snapshot(ctx, now, true)
}

// Current reads the latest verdicts directly from the alert engine.
func (s *Source) Current(now time.Time) alert.Status {
	return s.engine.Status(now, maxItems)
}

// ItemSnapshot reads the verdict and history coverage for one monitored item.
func (s *Source) ItemSnapshot(ctx context.Context, key store.ItemKey, now time.Time) (*Row, bool) {
	item, found := s.engine.ItemStatus(key, now)
	if !found {
		return nil, false
	}
	out := Snapshot{Items: []Row{
		{ItemStatus: item, LastLatencyMS: milliseconds(item.Latency)},
	}}
	s.loadItemDays(ctx, &out, []store.ItemKey{key}, now)
	return &out.Items[0], out.HistoryAvailable
}

func (s *Source) snapshot(ctx context.Context, now time.Time, force bool) Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()

	if !s.cachedAt.IsZero() {
		age := now.Sub(s.cachedAt)
		if age < 0 || (!force && age < cacheTTL) {
			return s.cached
		}
	}
	current := s.Current(now)
	summary := Summary{
		AsOf:      now.UTC(),
		Items:     make([]Row, len(current.Items)),
		Truncated: current.Truncated,
	}
	out := Snapshot{Summary: summary, Maintenance: current.Maintenance}
	keys := make([]store.ItemKey, len(current.Items))
	for index, item := range current.Items {
		keys[index] = item.ItemKey
		out.Items[index] = Row{ItemStatus: item, LastLatencyMS: milliseconds(item.Latency)}
	}
	s.loadItemDays(ctx, &out, keys, now)
	if s.store != nil && !out.HistoryAvailable && ctx.Err() != nil {
		return out
	}
	s.cached, s.cachedAt = out, now
	return out
}

func (s *Source) loadItemDays(
	ctx context.Context, out *Snapshot, keys []store.ItemKey, now time.Time,
) {
	if s.store == nil {
		return
	}
	readCtx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	days, err := s.store.ItemDays(readCtx, keys, now)
	if err == nil {
		out.HistoryAvailable = true
		out.addDays(days)
	}
}

func (s *Snapshot) addDays(days []store.ItemDay) {
	for _, day := range days {
		row := &s.Items[day.Index]
		row.LastFailureAt = day.LastFailureAt
		row.Failures24h += day.Failures24h
		if row.LastLatencyMS == nil {
			row.LastLatencyMS = milliseconds(day.Latency)
		}
		row.Days[day.Day] = Day{day.ObservedSeconds, day.HealthySeconds}
	}
	for index := range s.Items {
		row := &s.Items[index]
		var healthy float64
		for _, day := range row.Days {
			row.ObservedSeconds += day.ObservedSeconds
			healthy += day.HealthySeconds
		}
		if row.ObservedSeconds > 0 {
			row.Uptime = new(healthy / row.ObservedSeconds)
		}
	}
}

func milliseconds(latency *time.Duration) *float64 {
	if latency == nil {
		return nil
	}
	return new(float64(*latency) / float64(time.Millisecond))
}
