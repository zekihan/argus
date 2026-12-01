package probe

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zekihan/argus/internal/result"
)

func newScheduler(t *testing.T, items []Item, workers int, clock Clock) (*Scheduler, chan Sample) {
	t.Helper()
	samples := make(chan Sample, 1024)
	s, err := NewScheduler(items, workers, clock, func(ctx context.Context, sample Sample) {
		select {
		case samples <- sample:
		case <-ctx.Done():
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	return s, samples
}

func startScheduler(t *testing.T, s *Scheduler) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	synctest.Wait()
	return sync.OnceFunc(func() {
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Errorf("Run returned %v", err)
		}
	})
}

func takeSample(t *testing.T, samples <-chan Sample) Sample {
	t.Helper()
	select {
	case sample := <-samples:
		return sample
	default:
		t.Fatal("no completed sample")
		return Sample{}
	}
}

func pass(context.Context, Attempt) map[string]string {
	return map[string]string{"test": result.OK}
}

func TestSchedulerOffset(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		item := Item{ID: "lan/independent", Interval: time.Minute, Probe: pass}
		start := time.Now()
		due := firstDue(start, item)
		if due.Before(start) || !due.Before(start.Add(item.Interval)) {
			t.Fatalf("due %v outside first interval from %v", due, start)
		}
		if again := firstDue(due.Add(time.Nanosecond), item); !again.Equal(due.Add(item.Interval)) {
			t.Fatalf("restart changed phase: first %v, next %v", due, again)
		}
		if other := offset("lan/other", item.Interval); other == offset(item.ID, item.Interval) {
			t.Fatal("distinct IDs have the same offset")
		}

		s, samples := newScheduler(t, []Item{item}, 0, nil)
		defer startScheduler(t, s)()
		<-time.After(due.Sub(start) - time.Nanosecond)
		synctest.Wait()
		if len(samples) != 0 {
			t.Fatal("probe ran before its offset")
		}
		<-time.After(time.Nanosecond)
		synctest.Wait()
		if sample := takeSample(t, samples); !sample.StartedAt.Equal(due) {
			t.Fatalf("started %v, want %v", sample.StartedAt, due)
		}
	})
}

func TestQueueNowCoalescesPendingAndRunning(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		var starts int
		busy := Item{
			ID:       "test/busy",
			Interval: time.Hour,
			Probe: func(ctx context.Context, attempt Attempt) map[string]string {
				starts++
				select {
				case <-release:
				case <-ctx.Done():
				}
				return pass(ctx, attempt)
			},
		}
		pending := Item{ID: "test/pending", Interval: time.Hour, Probe: pass}
		s, samples := newScheduler(t, []Item{busy, pending}, 1, nil)
		s.QueueNow(busy.ID, busy.ID)
		defer startScheduler(t, s)()
		if starts != 1 {
			t.Fatalf("started %d times, want one running attempt", starts)
		}
		for range 20 {
			s.QueueNow("unknown", busy.ID, pending.ID, pending.ID)
		}
		synctest.Wait()
		if len(samples) != 0 {
			t.Fatal("work completed while the only worker was blocked")
		}
		close(release)
		synctest.Wait()
		for _, want := range []string{busy.ID, pending.ID, busy.ID} {
			if sample := takeSample(t, samples); sample.ItemID != want {
				t.Fatalf("completed %s, want %s", sample.ItemID, want)
			}
		}
		if len(samples) != 0 {
			t.Fatal("a duplicate QueueNow request ran")
		}
	})
}

func TestSchedulerCoalescesLateQueuedItem(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		busy := Item{
			ID: "test/busy", Interval: time.Hour, Timeout: time.Hour,
			Probe: func(ctx context.Context, attempt Attempt) map[string]string {
				select {
				case <-release:
				case <-ctx.Done():
				}
				return pass(ctx, attempt)
			},
		}
		late := Item{ID: "test/late", Interval: time.Second, Probe: pass}
		s, samples := newScheduler(t, []Item{busy, late}, 1, nil)
		s.QueueNow(busy.ID)
		defer startScheduler(t, s)()
		<-time.After(4 * time.Second)
		synctest.Wait()
		if len(samples) != 0 || len(s.ordinary) != 1 {
			t.Fatal("four missed schedules should occupy one queue slot")
		}
		close(release)
		synctest.Wait()
		if first, second := takeSample(
			t,
			samples,
		), takeSample(
			t,
			samples,
		); first.ItemID != busy.ID ||
			second.ItemID != late.ID ||
			len(samples) != 0 {
			t.Fatal("late work should run once")
		}
	})
}

type stalledClock struct {
	systemClock

	ticks chan time.Time
}

func (c stalledClock) After(time.Duration) <-chan time.Time { return c.ticks }

func TestSchedulerHealthAfterStall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clock := stalledClock{ticks: make(chan time.Time, 1)}
		item := Item{ID: "test/stalled", Interval: 10 * time.Second, Probe: pass}
		s, samples := newScheduler(t, []Item{item}, 1, clock)
		start := time.Now()
		if s.Health().Healthy(start) {
			t.Fatal("scheduler is healthy before its first tick")
		}
		defer startScheduler(t, s)()
		if h := s.Health(); !h.Healthy(start) || !h.Items[item.ID].LastCompleted.IsZero() ||
			h.Items[item.ID].MaxSampleAge != 30*time.Second {
			t.Fatalf("invalid startup health %+v", h)
		}
		s.QueueNow(item.ID)
		synctest.Wait()
		first := takeSample(t, samples)
		<-time.After(MaxTickAge + time.Second)
		now := time.Now()
		h := s.Health()
		if !h.LastTick.Equal(start) || h.Healthy(now) ||
			!h.Items[item.ID].LastCompleted.Equal(first.EndedAt) {
			t.Fatalf("invalid stalled health %+v", h)
		}
		h.LastTick = now
		if h.Healthy(now) {
			t.Fatal("a current tick cannot hide a stale sample")
		}

		clock.ticks <- now
		synctest.Wait()
		latest := takeSample(t, samples)
		clock.ticks <- now
		synctest.Wait()
		if len(samples) != 0 {
			t.Fatal("replayed a missed interval")
		}
		h = s.Health()
		if !h.Healthy(now) || !h.LastTick.Equal(now) ||
			!h.Items[item.ID].LastCompleted.Equal(latest.EndedAt) {
			t.Fatalf("invalid recovered health %+v", h)
		}
	})
}

func TestSchedulerTimeoutAndCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		item := Item{
			ID:       "test/timeout",
			Interval: time.Hour,
			Probe: func(ctx context.Context, attempt Attempt) map[string]string {
				<-ctx.Done()
				return pass(ctx, attempt)
			},
		}
		s, samples := newScheduler(t, []Item{item}, 0, nil)
		s.QueueNow(item.ID)
		stop := startScheduler(t, s)
		defer stop()
		<-time.After(DefaultTimeout - time.Nanosecond)
		synctest.Wait()
		if len(samples) != 0 {
			t.Fatal("timeout fired early")
		}
		<-time.After(time.Nanosecond)
		synctest.Wait()
		sample := takeSample(t, samples)
		if sample.Healthy || sample.Failures[probeDimension] != reasonTimeout ||
			sample.Latency != DefaultTimeout || sample.EndedAt.Sub(sample.StartedAt) != DefaultTimeout {
			t.Errorf("unexpected timeout sample %+v", sample)
		}
		s.QueueNow(item.ID)
		synctest.Wait()
		stop()
		if len(samples) != 0 {
			t.Error("published a canceled attempt")
		}
		if completed := s.Health().Items[item.ID].LastCompleted; !completed.Equal(sample.EndedAt) {
			t.Errorf("canceled attempt replaced completion time with %v", completed)
		}
	})
}

func TestReservedWorkersDuringMassTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var started atomic.Int32
		block := func(ctx context.Context, _ Attempt) map[string]string {
			started.Add(1)
			<-ctx.Done()
			return map[string]string{dimConnect: reasonTimeout}
		}
		items := make([]Item, 0, DefaultMaxConcurrent+3)
		ids := make([]string, 0, DefaultMaxConcurrent+1)
		for i := range DefaultMaxConcurrent + 1 {
			id := fmt.Sprintf("ordinary/%02d", i)
			items = append(items, Item{ID: id, Interval: time.Hour, Probe: block})
			ids = append(ids, id)
		}
		release := make(chan struct{})
		gate := Item{
			ID: "gate/test", Interval: time.Second, Gate: true,
			Probe: func(ctx context.Context, attempt Attempt) map[string]string {
				select {
				case <-release:
				case <-ctx.Done():
				}
				return pass(ctx, attempt)
			},
		}
		self := SelfTest()
		self.Interval = time.Second
		self.Probe = pass
		items = append(items, gate, self)

		s, samples := newScheduler(t, items, 0, nil)
		s.QueueNow(ids...)
		start := time.Now()
		defer startScheduler(t, s)()
		if n := started.Load(); n != DefaultMaxConcurrent {
			t.Fatalf("started %d ordinary probes, want %d", n, DefaultMaxConcurrent)
		}
		<-time.After(time.Second - time.Nanosecond)
		synctest.Wait()
		sample := takeSample(t, samples)
		if due := firstDue(start, self); sample.ItemID != self.ID ||
			!sample.StartedAt.Equal(due) || !sample.Healthy {
			t.Fatalf("unexpected self-test sample %+v, due %v", sample, due)
		}
		close(release)
		synctest.Wait()
		sample = takeSample(t, samples)
		if due := firstDue(start, gate); sample.ItemID != gate.ID ||
			!sample.StartedAt.Equal(due) || !sample.Healthy {
			t.Fatalf("unexpected gate sample %+v, due %v", sample, due)
		}
		if len(samples) != 0 || started.Load() != DefaultMaxConcurrent {
			t.Fatal("ordinary workers were not saturated")
		}
	})
}

func TestSchedulerScale(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		items := make([]Item, 0, 110)
		var active atomic.Int32
		var excess atomic.Bool
		for i := range 108 {
			items = append(items, Item{
				ID: fmt.Sprintf("public/path-%03d", i),
				Probe: func(ctx context.Context, _ Attempt) map[string]string {
					if active.Add(1) > DefaultMaxConcurrent {
						excess.Store(true)
					}
					<-ctx.Done()
					active.Add(-1)
					return map[string]string{dimConnect: reasonTimeout}
				},
			})
		}
		fast := Item{ID: "lan/router", Interval: time.Minute, Probe: pass}
		gate := Item{ID: "gate/internet", Interval: time.Minute, Gate: true, Probe: pass}
		items = append(items, fast, gate)

		s, samples := newScheduler(t, items, 0, nil)
		start := time.Now()
		defer startScheduler(t, s)()
		<-time.After(4 * time.Minute)
		synctest.Wait()

		if excess.Load() {
			t.Error("exceeded the ordinary worker limit")
		}
		checkScaleSamples(t, samples, start, fast, gate)
	})
}

func checkScaleSamples(t *testing.T, samples <-chan Sample, start time.Time, fast, gate Item) {
	t.Helper()
	due := map[string]time.Time{
		fast.ID: firstDue(start, fast),
		gate.ID: firstDue(start, gate),
	}
	counts := make(map[string]int)
	var timeouts int
	for len(samples) > 0 {
		sample := takeSample(t, samples)
		if scheduled, ok := due[sample.ItemID]; ok {
			slot := scheduled.Add(time.Duration(counts[sample.ItemID]) * time.Minute)
			if !sample.Healthy || sample.StartedAt.Before(slot) ||
				sample.EndedAt.Sub(slot) >= time.Minute {
				t.Fatalf("sample missed its schedule: %+v, due %v", sample, slot)
			}
			if sample.ItemID == fast.ID && counts[fast.ID] == 0 {
				checkContendedSample(t, sample, start, slot)
			}
			counts[sample.ItemID]++
			continue
		}
		if sample.Healthy || sample.Failures[dimConnect] != reasonTimeout ||
			sample.Latency != DefaultTimeout {
			t.Fatalf("unexpected sample %+v", sample)
		}
		timeouts++
	}
	if timeouts < 300 {
		t.Fatalf("only %d attempts timed out under load", timeouts)
	}
	for _, id := range []string{fast.ID, gate.ID} {
		if counts[id] != 4 {
			t.Errorf("%s completed %d samples in four intervals", id, counts[id])
		}
	}
}

func checkContendedSample(t *testing.T, sample Sample, start, due time.Time) {
	t.Helper()
	if !sample.StartedAt.After(due) || sample.EndedAt.Sub(start) >= time.Minute {
		t.Fatalf(
			"first LAN sample should wait in the busy pool and finish in a minute: %+v",
			sample,
		)
	}
}
