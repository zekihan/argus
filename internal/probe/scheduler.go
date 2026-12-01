// Package probe schedules bounded attempts and evaluates network probes.
package probe

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"sync"
	"time"

	"github.com/zekihan/argus/internal/result"
)

const (
	DefaultInterval      = time.Minute
	DefaultTimeout       = 10 * time.Second
	DefaultMaxConcurrent = 16
	reservedWorkers      = 2
	heartbeat            = time.Second
	MaxTickAge           = time.Minute
)

const (
	reasonTimeout  = "timeout"
	probeDimension = "probe"
)

// Clock supplies scheduler time, wakeups and attempt deadlines.
type Clock interface {
	Now() time.Time
	After(delay time.Duration) <-chan time.Time
	WithTimeout(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc)
}

type systemClock struct{}

func (systemClock) Now() time.Time { return time.Now() }

func (systemClock) After(delay time.Duration) <-chan time.Time { return time.After(delay) }

func (systemClock) WithTimeout(
	ctx context.Context, timeout time.Duration,
) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, timeout)
}

type Attempt struct {
	StartedAt time.Time
	Clock     Clock
	details   *Details
}

// Details holds typed observations safe for metrics and responses.
type Details struct {
	CertificateNotAfter time.Time
	DomainExpiry        time.Time
	DNSAnswers          []string
	Timings             result.PhaseTimings
}

func (a Attempt) Elapsed() time.Duration { return max(a.now().Sub(a.StartedAt), 0) }

func (a Attempt) certificate(expiry time.Time) {
	if a.details != nil &&
		(a.details.CertificateNotAfter.IsZero() || expiry.Before(a.details.CertificateNotAfter)) {
		a.details.CertificateNotAfter = expiry
	}
}

func (a Attempt) now() time.Time {
	if a.Clock == nil {
		return time.Now()
	}
	return a.Clock.Now()
}

func (a Attempt) withTimeout(
	ctx context.Context, timeout time.Duration,
) (context.Context, context.CancelFunc) {
	if a.Clock == nil {
		return context.WithTimeout(ctx, timeout)
	}
	return a.Clock.WithTimeout(ctx, timeout)
}

// Probe must stop when ctx is done. It returns one fixed result code per dimension.
type Probe func(ctx context.Context, attempt Attempt) map[string]string

type Item struct {
	ID           string
	Interval     time.Duration
	Timeout      time.Duration
	MaxSampleAge time.Duration
	Gate         bool
	Probe        Probe

	selfTest bool
}

type Sample struct {
	ItemID     string
	StartedAt  time.Time
	EndedAt    time.Time
	Healthy    bool
	Dimensions map[string]string
	Failures   map[string]string
	Latency    time.Duration
	Details    Details
}

// Sink receives completed attempts in per-item order. Calls for different items
// can overlap. The sink runs on the worker and must honor ctx on shutdown.
type Sink func(ctx context.Context, sample Sample)

type scheduledItem struct {
	item          Item
	next          time.Time
	lastCompleted time.Time
	queued        bool
	running       bool
	rerun         bool
}

type Scheduler struct {
	clock         Clock
	sink          Sink
	maxConcurrent int
	ordinary      chan *scheduledItem
	reserved      chan *scheduledItem

	mu        sync.Mutex
	items     map[string]*scheduledItem
	order     []*scheduledItem
	started   bool
	stopped   bool
	startedAt time.Time
	lastTick  time.Time
}

// NewScheduler registers the supplied items for one Run. Zero durations and
// worker count use the defaults. A nil clock uses system time.
func NewScheduler(items []Item, maxConcurrent int, clock Clock, sink Sink) (*Scheduler, error) {
	if maxConcurrent < 0 || sink == nil {
		return nil, errors.New("invalid probe scheduler options")
	}
	if maxConcurrent == 0 {
		maxConcurrent = DefaultMaxConcurrent
	}
	if clock == nil {
		clock = systemClock{}
	}
	s := &Scheduler{
		clock:         clock,
		sink:          sink,
		maxConcurrent: maxConcurrent,
		ordinary:      make(chan *scheduledItem, len(items)),
		reserved:      make(chan *scheduledItem, len(items)),
		items:         make(map[string]*scheduledItem, len(items)),
		order:         make([]*scheduledItem, 0, len(items)),
	}
	for _, item := range items {
		if item.ID == "" || item.Probe == nil || (item.ID == SelfTestID && !item.selfTest) {
			return nil, errors.New("invalid probe item")
		}
		if _, exists := s.items[item.ID]; exists {
			return nil, errors.New("duplicate probe item")
		}
		if err := item.setDefaults(); err != nil {
			return nil, err
		}
		entry := &scheduledItem{item: item}
		s.items[item.ID] = entry
		s.order = append(s.order, entry)
	}
	return s, nil
}

func (i *Item) setDefaults() error {
	if i.Interval < 0 || i.Timeout < 0 || i.MaxSampleAge < 0 {
		return errors.New("invalid probe duration")
	}
	if i.Interval == 0 {
		i.Interval = DefaultInterval
	}
	if i.Timeout == 0 {
		i.Timeout = DefaultTimeout
	}
	if i.MaxSampleAge == 0 {
		const maxDuration = time.Duration(1<<63 - 1)
		i.MaxSampleAge = min(i.Interval, maxDuration/3) * 3
	}
	return nil
}

func offset(id string, interval time.Duration) time.Duration {
	if interval <= 0 {
		panic("probe interval must be positive")
	}
	hash := sha256.Sum256([]byte(id))
	// #nosec G115 -- The remainder is less than the positive time.Duration interval.
	return time.Duration(binary.BigEndian.Uint64(hash[:8]) % uint64(interval))
}

func firstDue(now time.Time, item Item) time.Time {
	due := now.Truncate(item.Interval).Add(offset(item.ID, item.Interval))
	if due.Before(now) {
		due = due.Add(item.Interval)
	}
	return due
}

func (e *scheduledItem) advance(now time.Time) {
	if !e.next.After(now) {
		interval := e.item.Interval
		e.next = now.Add(interval - now.Sub(e.next)%interval)
	}
}

// QueueNow requests one immediate attempt per known ID. A request during an
// attempt schedules one follow-up, so a sample already in flight can't satisfy it.
func (s *Scheduler) QueueNow(ids ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return
	}
	for _, id := range ids {
		entry := s.items[id]
		if entry == nil {
			continue
		}
		if entry.running {
			entry.rerun = true
		} else {
			s.enqueue(entry)
		}
	}
}

// Run serves the registered items until ctx ends and waits for the workers.
func (s *Scheduler) Run(ctx context.Context) error {
	if !s.start() {
		return errors.New("probe scheduler already started")
	}
	var workers sync.WaitGroup
	for range s.maxConcurrent {
		workers.Go(func() { s.work(ctx, s.ordinary) })
	}
	for range reservedWorkers {
		workers.Go(func() { s.work(ctx, s.reserved) })
	}
	for ctx.Err() == nil {
		delay := s.tick()
		select {
		case <-ctx.Done():
		case <-s.clock.After(delay):
		}
	}
	s.mu.Lock()
	s.stopped = true
	s.mu.Unlock()
	workers.Wait()
	return ctx.Err()
}

// Health is a point-in-time snapshot suitable for watchdog freshness checks.
type Health struct {
	StartedAt time.Time
	LastTick  time.Time
	Items     map[string]ItemHealth
}

type ItemHealth struct {
	LastCompleted time.Time
	MaxSampleAge  time.Duration
}

func (s *Scheduler) Health() Health {
	s.mu.Lock()
	defer s.mu.Unlock()

	health := Health{
		StartedAt: s.startedAt,
		LastTick:  s.lastTick,
		Items:     make(map[string]ItemHealth, len(s.items)),
	}
	for id, entry := range s.items {
		health.Items[id] = ItemHealth{
			LastCompleted: entry.lastCompleted,
			MaxSampleAge:  entry.item.MaxSampleAge,
		}
	}
	return health
}

func (s *Scheduler) enqueue(entry *scheduledItem) {
	if entry.queued {
		return
	}
	entry.queued = true
	if entry.item.Gate || entry.item.selfTest {
		s.reserved <- entry
	} else {
		s.ordinary <- entry
	}
}

func (s *Scheduler) start() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started {
		return false
	}
	s.started = true
	s.startedAt = s.clock.Now()
	for _, entry := range s.order {
		entry.next = firstDue(s.startedAt, entry.item)
	}
	return true
}

func (s *Scheduler) tick() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.clock.Now()
	s.lastTick = now
	delay := heartbeat
	for _, entry := range s.order {
		if !entry.next.After(now) {
			entry.advance(now)
			if !entry.running {
				s.enqueue(entry)
			}
		}
		delay = min(delay, entry.next.Sub(now))
	}
	return delay
}

func (s *Scheduler) work(ctx context.Context, queue <-chan *scheduledItem) {
	for {
		select {
		case <-ctx.Done():
			return
		case entry := <-queue:
			if ctx.Err() != nil {
				return
			}
			s.runItem(ctx, entry)
		}
	}
}

func (s *Scheduler) runItem(ctx context.Context, entry *scheduledItem) {
	s.mu.Lock()
	start := s.clock.Now()
	entry.queued = false
	entry.running = true
	entry.advance(start)
	s.mu.Unlock()

	sample := s.sample(ctx, entry.item, start)
	if ctx.Err() == nil {
		s.mu.Lock()
		entry.lastCompleted = sample.EndedAt
		s.mu.Unlock()
		s.sink(ctx, sample)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	entry.advance(s.clock.Now())
	entry.running = false
	if entry.rerun && ctx.Err() == nil {
		entry.rerun = false
		s.enqueue(entry)
	}
}

func (s *Scheduler) sample(ctx context.Context, item Item, start time.Time) Sample {
	remaining := item.Timeout - s.clock.Now().Sub(start)
	attemptCtx, cancel := s.clock.WithTimeout(ctx, remaining)
	defer cancel()
	var details Details
	dimensions := item.Probe(
		attemptCtx,
		Attempt{StartedAt: start, Clock: s.clock, details: &details},
	)
	end := s.clock.Now()
	sample := sampleFrom(item.ID, start, end, dimensions,
		end.Sub(start) >= item.Timeout || errors.Is(attemptCtx.Err(), context.DeadlineExceeded))
	sample.Details = details
	return sample
}

func sampleFrom(
	id string,
	start, end time.Time,
	dimensions map[string]string,
	timedOut bool,
) Sample {
	// Take ownership of the returned data, including when the probe reuses an
	// immutable map across attempts.
	results := make(map[string]string, len(dimensions))
	failures := make(map[string]string)
	var hasTimeout bool
	for name, code := range dimensions {
		if code == "" {
			code = "unknown"
		}
		hasTimeout = hasTimeout || code == reasonTimeout
		results[name] = code
		if !result.Healthy(code) {
			failures[name] = code
		}
	}
	switch {
	case timedOut && !hasTimeout:
		results[probeDimension] = reasonTimeout
		failures[probeDimension] = reasonTimeout
	case len(results) == 0:
		results[probeDimension] = "unknown"
		failures[probeDimension] = "unknown"
	}
	return Sample{
		ItemID:     id,
		StartedAt:  start,
		EndedAt:    end,
		Healthy:    len(failures) == 0,
		Dimensions: results,
		Failures:   failures,
		Latency:    max(end.Sub(start), 0),
	}
}

// Healthy gives each item its maximum sample age as startup grace.
func (h Health) Healthy(now time.Time) bool {
	if !recent(now, h.LastTick, MaxTickAge) {
		return false
	}
	for _, item := range h.Items {
		at := item.LastCompleted
		if at.IsZero() {
			at = h.StartedAt
		}
		if !recent(now, at, item.MaxSampleAge) {
			return false
		}
	}
	return true
}

func recent(now, at time.Time, maxAge time.Duration) bool {
	age := now.Sub(at)
	return !at.IsZero() && age >= 0 && age <= maxAge
}
