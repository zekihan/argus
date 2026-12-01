package runner

import (
	"context"
	"log/slog"
	"maps"
	"sync"
	"time"

	"github.com/zekihan/argus/internal/store"
)

// FirstSeen tracks conditions that have been observed continuously, with
// optional restart recovery when the runner has a store.
type FirstSeen struct {
	mu      sync.Mutex
	started time.Time
	since   map[string]time.Time
	touched map[string]bool

	at        time.Time
	restored  store.Timers
	resumeFor time.Duration
}

func NewFirstSeen() *FirstSeen {
	return &FirstSeen{since: map[string]time.Time{}, touched: map[string]bool{}}
}

// Begin starts one sample. Keys not observed active before End are forgotten.
func (f *FirstSeen) Begin(now time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.started.IsZero() {
		f.started = now
		gap := now.Sub(f.restored.ObservedAt)
		if gap >= 0 && gap <= f.resumeFor {
			for key, since := range f.restored.Since {
				if !since.IsZero() && !since.After(f.restored.ObservedAt) {
					f.since[key] = since
				}
			}
		}
	}
	f.at = now
	f.touched = map[string]bool{}
}

// Active records whether the condition key holds in this sample and returns
// how long it has held continuously (zero when it does not hold).
func (f *FirstSeen) Active(key string, active bool, now time.Time) time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !active {
		delete(f.since, key)
		return 0
	}
	f.touched[key] = true
	since, ok := f.since[key]
	if !ok {
		f.since[key] = now
		return 0
	}
	return now.Sub(since)
}

// End forgets conditions that were not observed in this sample.
func (f *FirstSeen) End() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for key := range f.since {
		if !f.touched[key] {
			delete(f.since, key)
		}
	}
}

// Observed is how long this process has been sampling.
func (f *FirstSeen) Observed(now time.Time) time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.started.IsZero() {
		return 0
	}
	return now.Sub(f.started)
}

type timerAttempt struct {
	tracker     *FirstSeen
	check       string
	started, at time.Time
	since       map[string]time.Time
}

func (r *Runner) prepareTimers(ctx context.Context, e *entry) *timerAttempt {
	f := e.firstSeen
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.started.IsZero() {
		readCtx, cancel := context.WithTimeout(ctx, storeTimeout)
		defer cancel()
		restored, err := r.store.LoadTimers(readCtx, e.check.Name())
		if err != nil && ctx.Err() == nil {
			r.logger.ErrorContext(ctx, "Store timers unavailable",
				slog.String("check", e.check.Name()),
				slog.String("code", "read_failed"),
			)
		}
		f.restored = restored
		f.resumeFor = max(10*time.Minute, 2*e.timing.Interval)
	}
	return &timerAttempt{
		tracker: f, check: e.check.Name(), started: f.started, at: f.at, since: maps.Clone(f.since),
	}
}

func (a *timerAttempt) finish(success bool) *store.Timers {
	f := a.tracker
	f.mu.Lock()
	defer f.mu.Unlock()
	if !success {
		f.started, f.at, f.since = a.started, a.at, a.since
		return nil
	}
	if f.at.IsZero() || f.at.Equal(a.at) {
		return nil
	}
	f.restored = store.Timers{}
	return &store.Timers{Check: a.check, ObservedAt: f.at, Since: maps.Clone(f.since)}
}
