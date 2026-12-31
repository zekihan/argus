package alert

import (
	"context"
	"encoding/json"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zekihan/argus/internal/config"
	"github.com/zekihan/argus/internal/store"
)

var monday = time.Date(2026, time.November, 30, 6, 0, 0, 0, time.UTC)

const (
	testCheck = "check"
	testGate  = config.APIServerGate
	testItem  = "item"
	testDim   = "health"
	testFail  = "unavailable"
)

type scenario struct {
	t      *testing.T
	now    time.Time
	e      *Engine
	cfg    config.Alerting
	specs  []Collection
	db     *store.Store
	dbPath string
	queued []string
}

func newScenario(t *testing.T, specs ...Collection) *scenario {
	t.Helper()
	s := &scenario{
		t: t, now: monday, specs: specs,
		cfg: config.Alerting{Mode: config.ModeOn, GroupWaitSeconds: new(0)},
	}
	s.start()
	return s
}

func collection(route string, after, resolve time.Duration, failures int) Collection {
	return Collection{
		Route: route, Producer: route, Unit: config.UnitCollection,
		Interval: time.Minute, MaxAge: 3 * time.Minute,
		Policy: config.Policy{Failure: config.FailurePolicy{
			After:       after,
			MinFailures: failures,
			Notify:      config.NotifyPage,
			Reminder:    24 * time.Hour,
		}, ResolveAfter: resolve},
	}
}

func (s *scenario) start() {
	s.t.Helper()
	e, err := New(s.t.Context(), Options{
		Config: s.cfg, Collections: s.specs, Store: s.db,
		Logger: slog.New(slog.DiscardHandler), Now: func() time.Time { return s.now },
		QueueNow: func(producers ...string) { s.queued = append(s.queued, producers...) },
	})
	if err != nil {
		s.t.Fatal(err)
	}
	s.e = e
}

func (s *scenario) at(minutes int) { s.now = monday.Add(time.Duration(minutes) * time.Minute) }

func (s *scenario) sample(route string, failures ...string) {
	s.t.Helper()
	s.send(sample(route, "", s.now, s.now, failures...))
}

func (s *scenario) send(samples ...store.Sample) {
	s.t.Helper()
	s.e.Observe(s.t.Context(), store.Batch{Samples: samples})
}

func sample(route, item string, start, ended time.Time, failures ...string) store.Sample {
	dimensions := make(map[string]string)
	for _, dimension := range failures {
		dimensions[dimension] = testFail
	}
	return store.Sample{
		Collection: route, Item: item, StartedAt: start, EndedAt: ended,
		Healthy: len(failures) == 0, Failures: dimensions,
	}
}

func (s *scenario) tick() { s.e.Tick(s.t.Context(), s.now) }

func (s *scenario) messages() []message {
	s.tick()
	return s.e.candidates(config.ModeOn, s.now, nil)
}

func (s *scenario) expect(kind string) message {
	s.t.Helper()
	found := s.messages()
	if len(found) != 1 || found[0].kind != kind {
		s.t.Fatalf("at %s, expected %s, got %v", s.now, kind, summarize(found))
	}
	return found[0]
}

func summarize(messages []message) []string {
	out := make([]string, 0, len(messages))
	for _, m := range messages {
		out = append(out, m.i.String()+":"+m.kind)
	}
	return out
}

func (s *scenario) empty() {
	s.t.Helper()
	if messages := s.messages(); len(messages) != 0 {
		s.t.Fatalf("at %s, unexpected messages %v", s.now, summarize(messages))
	}
}

func (s *scenario) persist() {
	s.t.Helper()
	s.dbPath = filepath.Join(s.t.TempDir(), "argus.db")
	db, err := store.Open(s.t.Context(), s.dbPath, false, nil)
	if err != nil {
		s.t.Fatal(err)
	}
	s.t.Cleanup(func() { _ = db.Close(context.Background()) })
	s.db = db
	s.start()
}

func TestWindowsRequireElapsedTimeAndDistinctSamples(t *testing.T) {
	s := newScenario(t, collection(testCheck, 2*time.Minute, time.Minute, 3))
	s.sample(testCheck, testDim)
	s.at(2)
	s.empty()
	s.sample(testCheck, testDim)
	s.sample(testCheck, testDim)
	s.empty()
	s.at(3)
	s.sample(testCheck, testDim)
	m := s.expect(kindFiring)
	m.i.Real = m.next
	s.at(4)
	s.sample(testCheck)
	s.empty()
	s.at(5)
	s.empty()
	s.sample(testCheck)
	s.expect(kindResolved)
}

func TestRotatingCollectionFailuresAndQuietUpdate(t *testing.T) {
	s := newScenario(t, collection(testCheck, 2*time.Minute, 0, 2))
	fail := func(item string) store.Sample { return sample(testCheck, item, s.now, s.now, testDim) }
	s.send(fail("a"))
	s.at(1)
	s.send(fail("b"))
	s.at(2)
	s.send(fail("c"))
	m := s.expect(kindFiring)
	m.i.Real = m.next
	s.at(3)
	s.send(fail("c"), fail("d"))
	m = s.expect(kindUpdate)
	if !m.quiet || !slices.Equal(m.next.Items, []string{"c", "d"}) {
		t.Fatal(m.next, m.quiet)
	}
}

func TestIndependentDimensionsEscalateAndDeescalate(t *testing.T) {
	quietDimension := "quiet"
	spec := collection(testCheck, 3*time.Minute, 0, 2)
	spec.Policy.Dimensions = map[string]config.DimensionOverride{
		quietDimension: {Notify: config.NotifyQuiet, AfterSeconds: new(0), MinFailures: new(1)},
		"robustness":   {Notify: config.NotifyNone},
	}
	s := newScenario(t, spec)
	s.sample(testCheck, quietDimension, testDim)
	m := s.expect(kindFiring)
	if !m.quiet || len(m.i.Failures) != 1 {
		t.Fatal(m.i.Failures, m.quiet)
	}
	m.i.Real = m.next
	s.at(2)
	s.sample(testCheck, quietDimension, testDim)
	s.empty()
	s.at(3)
	s.sample(testCheck, quietDimension, testDim)
	m = s.expect(kindEscalation)
	if m.quiet {
		t.Fatal("escalation did not page")
	}
	m.i.Real = m.next
	s.at(4)
	s.sample(testCheck, quietDimension)
	m = s.expect(kindDeescalation)
	m.i.Real = m.next
	s.at(5)
	s.sample(testCheck, "robustness")
	s.expect(kindResolved)
}

func TestStalledCollectorAdvancesOnlyThroughTimedSamples(t *testing.T) {
	s := newScenario(t, collection(testCheck, 2*time.Minute, 0, 3))
	s.at(15)
	s.empty()
	s.sample(testCheck)
	s.at(18)
	s.empty()
	s.at(19)
	s.empty()
	s.tick()
	s.at(20)
	s.empty()
	s.at(21)
	m := s.expect(kindFiring)
	if m.i.Reason != staleReason || s.e.Fresh(s.now) {
		t.Fatal(m.i.Reason, s.e.Fresh(s.now))
	}
}

func gatedScenario(t *testing.T) *scenario {
	t.Helper()
	g := collection(testGate, 3*time.Minute, 0, 2)
	g.Gate, g.BuiltIn = testGate, true
	d := collection(testCheck, 3*time.Minute, 0, 2)
	d.DependsOn = []string{testGate}
	return newScenario(t, g, d)
}

func TestAttemptStraddlingGateRecoveryDoesNotCount(t *testing.T) {
	s := gatedScenario(t)
	s.sample(testGate)
	s.sample(testCheck, testDim)
	s.at(1)
	s.sample(testGate, testDim)
	s.sample(testCheck, testDim)
	s.at(2)
	s.sample(testGate)
	s.send(sample(testCheck, "", s.now.Add(-time.Second), s.now, testDim))
	for minute := 3; minute <= 5; minute++ {
		s.at(minute)
		s.sample(testGate)
		s.sample(testCheck, testDim)
		s.empty()
	}
	s.at(6)
	s.sample(testGate)
	s.sample(testCheck, testDim)
	if s.expect(kindFiring).i.Collection != testCheck || !slices.Contains(s.queued, testCheck) {
		t.Fatal("dependent did not page after its own window")
	}
}

func TestFlappingGateAndDependentCap(t *testing.T) {
	s := gatedScenario(t)
	for minute := range 10 {
		s.at(minute)
		if minute%3 == 0 {
			s.sample(testGate, testDim)
			s.sample(testCheck, collectionDimension)
		} else {
			s.sample(testGate)
			s.sample(testCheck, testDim)
		}
		switch minute {
		case 7:
			m := s.expect(kindFiring)
			if m.i.Collection != testGate || m.i.Reason != flappingReason || m.blocked != 1 {
				t.Fatal(m.i, m.blocked)
			}
			m.i.Real = m.next
		case 9:
			m := s.expect(kindFiring)
			if m.i.Collection != testCheck || m.i.CappedBy != testGate {
				t.Fatal(m.i)
			}
			m.i.Real = m.next
		default:
			s.empty()
		}
	}
	for minute := 10; minute < 20; minute++ {
		s.at(minute)
		s.sample(testGate)
		s.sample(testCheck, testDim)
		if minute < 19 {
			s.empty()
		} else if s.expect(kindResolved).i.Collection != testGate {
			t.Fatal("flapping gate did not resolve")
		}
	}
}

func TestGateCapCannotBorrowAnotherDimensionsWindow(t *testing.T) {
	s := gatedScenario(t)
	s.specs[1].Policy = (&config.Alerting{}).ResolvedPolicies()["cluster"]
	s.start()
	for minute := range 13 {
		s.at(minute)
		if minute == 1 || minute == 5 {
			s.sample(testGate, testDim)
		} else {
			s.sample(testGate)
		}
		failures := []string{"instances"}
		if minute >= 9 {
			failures = append(failures, "available")
		}
		s.send(sample(testCheck, testItem, s.now, s.now, failures...))
		if minute < 12 {
			s.empty()
		}
	}
	m := s.expect(kindFiring)
	if m.i.CappedBy != "" || len(m.i.Failures) != 1 || m.i.Failures[0].Dimension != "available" {
		t.Fatal(m.i.CappedBy, m.i.Failures)
	}
}

func TestGateCapCountsRecoveriesSinceDimensionFailed(t *testing.T) {
	s := gatedScenario(t)
	s.specs[0].Policy.Failure.After = time.Hour
	s.specs[1].Policy = (&config.Alerting{}).ResolvedPolicies()["cluster"]
	s.start()
	for minute := range 15 {
		s.at(minute)
		if minute == 1 || minute == 3 || minute >= 5 {
			s.sample(testGate, testDim)
		} else {
			s.sample(testGate)
		}
		if minute >= 5 {
			s.sample(testCheck, "instances", "available")
		} else {
			s.sample(testCheck, "instances")
		}
		s.empty()
	}
}

func TestLegacyIncidentRunCannotCapFirstCollectorFailure(t *testing.T) {
	s := gatedScenario(t)
	s.specs[1].Policy.Failure.After = time.Hour
	s.specs[1].Policy.Dimensions = map[string]config.DimensionOverride{
		collectionDimension: {AfterSeconds: new(180)},
	}
	s.persist()
	for minute := range 9 {
		s.at(minute)
		if minute == 1 || minute == 5 {
			s.sample(testGate, testDim)
		} else {
			s.sample(testGate)
		}
		s.sample(testCheck, testDim)
		s.empty()
	}
	// Older documents counted every failure in one incident-wide run.
	i := s.e.collections[testCheck].subject("").current
	raw, err := json.Marshal(map[string]any{
		"id":      i.ID,
		"key":     i.Key,
		"state":   pending,
		"started": monday,
		"last":    s.now,
		"windows": map[string]window{
			testDim: {Eligible: monday.Add(6 * time.Minute), EligibleCount: 3},
		},
		"continuous": failureRun{
			Start:      monday,
			Count:      9,
			Recoveries: map[string]uint64{testGate: 0},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.db.WriteAlerts(t.Context(), store.AlertWrite{Incidents: []store.Incident{{
		ID: i.ID, Collection: testCheck, Active: true, Document: raw,
	}}}); err != nil {
		t.Fatal(err)
	}
	s.at(9)
	s.start()
	s.sample(testGate)
	s.sample(testCheck, collectionDimension)
	s.empty()
	rows, err := s.db.ActiveIncidents(t.Context())
	if err != nil || len(rows) != 1 ||
		!strings.Contains(string(rows[0].Document), `"continuous":`) {
		t.Fatalf("legacy run was not preserved for rollback: %v", err)
	}
}

func TestDimensionCapSurvivesShortRestart(t *testing.T) {
	s := gatedScenario(t)
	s.persist()
	for minute := range 10 {
		s.at(minute)
		if minute == 6 {
			s.start()
		}
		if minute == 1 || minute == 5 || minute >= 8 {
			s.sample(testGate, testDim)
		} else {
			s.sample(testGate)
		}
		s.sample(testCheck, testDim)
		if minute < 9 {
			s.empty()
		}
	}
	if m := s.expect(kindFiring); m.i.Collection != testCheck || m.i.CappedBy != testGate {
		t.Fatal(m.i)
	}
}

func TestIsolatedGateFailuresDoNotFlap(t *testing.T) {
	s := gatedScenario(t)
	for minute := range 20 {
		s.at(minute)
		if minute%5 == 1 {
			s.sample(testGate, testDim)
		} else {
			s.sample(testGate)
		}
		s.sample(testCheck)
		s.empty()
	}
}

func TestContinuousGateOutageDoesNotPageDependents(t *testing.T) {
	s := gatedScenario(t)
	for minute := range 15 {
		s.at(minute)
		s.sample(testGate, testDim)
		s.sample(testCheck, testDim)
		if minute == 3 {
			m := s.expect(kindFiring)
			if m.i.Collection != testGate || m.blocked != 1 {
				t.Fatal(m.i, m.blocked)
			}
			m.i.Real = m.next
		} else {
			s.empty()
		}
	}
	s.at(16)
	s.sample(testGate)
	s.sample(testCheck)
	s.expect(kindResolved)
}

func TestGateAndItemModesAreIndependent(t *testing.T) {
	s := gatedScenario(t)
	s.specs[1].Gate, s.specs[1].DependsOn = "", nil
	s.specs[1].Route, s.specs[1].Producer = "probes/lan", "probes/lan"
	s.cfg.Modes = map[string]string{"probes/*": config.ModeShadow, "*": config.ModeOff}
	s.start()
	for minute := range 4 {
		s.at(minute)
		s.sample(testGate, testDim)
		s.sample("probes/lan", testDim)
	}
	if m := s.expect(kindFiring); m.i.Collection != testGate {
		t.Fatal(m.i)
	}
	probe := s.e.collections["probes/lan"].subject("").current
	if probe == nil || probe.Shadow.Level != page || probe.Real.Level != none {
		t.Fatal("probe did not use shadow mode")
	}
}

func TestMaintenanceBoundariesAndRestart(t *testing.T) {
	s := newScenario(t, collection(testCheck, 0, 0, 1))
	s.cfg.Maintenance = []config.Maintenance{{
		Name: "work", Weekdays: []string{"mon"}, Start: "06:01", Minutes: 5,
	}}
	s.persist()
	s.at(1)
	s.sample(testCheck, testDim)
	s.empty()
	s.at(2)
	s.start()
	s.sample(testCheck, testDim)
	s.empty()
	s.at(6)
	s.sample(testCheck, testDim)
	m := s.expect(kindFiring)
	m.i.Real = m.next
	s.at(1 + 7*24*60)
	s.sample(testCheck)
	s.expect(kindResolved)
}

func TestMaintenanceScopesMatchAcrossSlashes(t *testing.T) {
	spec := collection("longhorn/volumes/ns", 0, 0, 1)
	spec.Scope = "checks/volumes"
	for _, pattern := range []string{"longhorn*", "checks?volumes"} {
		t.Run(pattern, func(t *testing.T) {
			s := newScenario(t, spec)
			s.cfg.Maintenance = []config.Maintenance{{
				Name: "work", Weekdays: []string{"mon"}, Start: "06:00", Minutes: 10,
				Scope: []string{pattern},
			}}
			s.start()
			s.sample(spec.Route, testDim)
			s.empty()
			s.at(10)
			s.sample(spec.Route, testDim)
			s.expect(kindFiring)
		})
	}
}

func TestRestartWindowAndFreshResolution(t *testing.T) {
	for _, gap := range []int{3, 13} {
		t.Run((time.Duration(gap) * time.Minute).String(), func(t *testing.T) {
			s := newScenario(t, collection(testCheck, 3*time.Minute, 2*time.Minute, 2))
			s.persist()
			s.sample(testCheck, testDim)
			s.at(1)
			s.sample(testCheck, testDim)
			s.empty()
			s.at(gap)
			s.start()
			s.empty()
			s.sample(testCheck, testDim)
			if gap > 10 {
				s.empty()
				s.at(gap + 3)
				s.sample(testCheck, testDim)
			}
			m := s.expect(kindFiring)
			m.i.Real = m.next
			s.e.mark(m.i)
			s.tick()
			s.at(20)
			s.start()
			s.sample(testCheck)
			s.empty()
			s.at(21)
			s.sample(testCheck)
			s.empty()
			s.at(22)
			s.sample(testCheck)
			s.expect(kindResolved)
		})
	}
}

func TestRemovedItemAndQuietDimensionsInShadow(t *testing.T) {
	spec := collection(testCheck, 0, 0, 1)
	spec.Unit = config.UnitItem
	spec.Policy.Failure.Notify = config.NotifyQuiet
	spec.Policy.Failure.Reminder = time.Minute
	spec.Policy.Dimensions = map[string]config.DimensionOverride{
		"urgent": {Notify: config.NotifyPage},
	}
	s := newScenario(t, spec)
	s.cfg.Mode = config.ModeShadow
	s.persist()
	observe := func(dimensions ...string) {
		s.send(sample(testCheck, testItem, s.now, s.now, dimensions...))
		s.tick()
	}
	observe(testDim)
	s.at(1)
	observe(testDim)
	s.at(2)
	observe(testDim, "urgent")
	s.at(3)
	s.start()
	s.e.Observe(t.Context(), store.Batch{
		Summaries: []store.Sample{sample(testCheck, "", s.now, s.now)},
		Inventory: map[string][]string{testCheck: {}},
	})
	s.tick()
	rows, err := s.db.Notifications(t.Context(), 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	kinds := make([]string, 0, len(rows))
	for _, row := range rows {
		if row.Outcome != config.ModeShadow {
			t.Fatal(row)
		}
		kinds = append(kinds, row.Kind)
	}
	if !slices.Equal(kinds, []string{kindFiring, kindReminder, kindEscalation, kindResolved}) {
		t.Fatal(kinds)
	}
	if outbox, err := s.db.Outbox(t.Context()); err != nil || len(outbox) != 0 {
		t.Fatal(outbox, err)
	}
}

func TestSelfTestNeedsBothTransitionsAndIgnoresMaintenance(t *testing.T) {
	for _, behavior := range []string{"healthy", "never_recovers", "cycles"} {
		t.Run(behavior, func(t *testing.T) {
			s := newScenario(t)
			s.now = monday.AddDate(0, 0, -1).Add(-2*time.Hour - 34*time.Minute)
			s.cfg.Maintenance = []config.Maintenance{{
				Name: "sunday", Weekdays: []string{"sun"}, Start: "03:25", Minutes: 25,
			}}
			s.cfg.Mute = []config.Mute{{
				Item: "argus/selftest", Until: s.now.Add(time.Hour), Reason: "test",
			}}
			s.start()
			for minute := range 47 {
				var failures []string
				if behavior == "never_recovers" || behavior == "cycles" && minute/15%2 == 0 {
					failures = []string{testDim}
				}
				s.send(sample(SelfTestCollection, SelfTestItem, s.now, s.now, failures...))
				s.tick()
				s.now = s.now.Add(time.Minute)
			}
			if good := s.e.SelfTestOK(s.now); good != (behavior == "cycles") {
				t.Fatal(behavior, good)
			}
			if len(s.e.incidents) != 0 {
				t.Fatal("self-test state escaped into the persisted incident set")
			}
		})
	}
}

func TestMuteExcludesItemsButKeepsCollectionActive(t *testing.T) {
	s := newScenario(t, collection(testCheck, time.Minute, 0, 2))
	s.cfg.Mute = []config.Mute{
		{Item: "check/a", Until: monday.Add(3 * time.Minute), Reason: "work"},
	}
	s.start()
	for minute := range 2 {
		s.at(minute)
		s.send(sample(testCheck, "a", s.now, s.now, testDim))
		s.empty()
	}
	for minute := 2; minute <= 3; minute++ {
		s.at(minute)
		s.send(
			sample(testCheck, "a", s.now, s.now, testDim),
			sample(testCheck, "b", s.now, s.now, testDim),
		)
	}
	m := s.expect(kindFiring)
	if !slices.Equal(m.i.Items, []string{"a", "b"}) {
		t.Fatal(m.i.Items)
	}
}

func TestMissingExpectedItemWithHealthyCollectionFailsClosed(t *testing.T) {
	spec := collection(testCheck, 0, 0, 1)
	spec.Unit = config.UnitItem
	s := newScenario(t, spec)
	missing := sample(testCheck, testItem, s.now, s.now, collectionDimension)
	missing.Failures[collectionDimension] = "missing"
	s.e.Observe(t.Context(), store.Batch{
		Summaries: []store.Sample{sample(testCheck, "", s.now, s.now)},
		Samples:   []store.Sample{missing},
	})
	if m := s.expect(kindFiring); m.i.Item != testItem || m.i.Reason != "missing" {
		t.Fatal(m.i)
	}
}

func TestClosedShadowIncidentResolvesAfterRestart(t *testing.T) {
	s := newScenario(t, collection(testCheck, 0, 0, 1))
	s.cfg.Mode = config.ModeShadow
	s.cfg.GroupWaitSeconds = new(30)
	s.persist()
	s.sample(testCheck, testDim)
	s.tick()
	s.now = s.now.Add(30 * time.Second)
	s.tick()
	s.at(1)
	s.sample(testCheck)
	s.tick()
	s.now = s.now.Add(5 * time.Second)
	s.start()
	s.tick()
	s.now = s.now.Add(30 * time.Second)
	s.tick()
	rows, err := s.db.Notifications(t.Context(), 0, 10)
	if err != nil || len(rows) != 2 || rows[1].Kind != kindResolved {
		t.Fatal(rows, err)
	}
	if active, err := s.db.ActiveIncidents(t.Context()); err != nil || len(active) != 0 {
		t.Fatal(active, err)
	}
}

func TestCollectorErrorsPreserveFailureWindows(t *testing.T) {
	for name, dimension := range map[string]string{
		"backups": "freshness", "certificates": "expiry",
	} {
		t.Run(name, func(t *testing.T) {
			alerts := config.Alerting{}
			spec := collection(testCheck, 0, 0, 1)
			spec.Policy = alerts.ResolvedPolicies()[name]
			s := newScenario(t, spec)
			for minute := 0; minute <= int(spec.Policy.Failure.After.Minutes()); minute++ {
				s.at(minute)
				if minute%3 == 2 {
					s.sample(testCheck, collectionDimension)
				} else {
					s.sample(testCheck, dimension)
				}
			}
			if m := s.expect(
				kindFiring,
			); len(m.i.Failures) != 1 ||
				m.i.Failures[0].Dimension != dimension {
				t.Fatal(m.i.Failures)
			}
		})
	}
}

func TestOpaqueSamplesDoNotCountAsDimensionFailures(t *testing.T) {
	s := newScenario(t, collection(testCheck, 0, 0, 3))
	s.sample(testCheck, testDim)
	for _, minute := range []int{1, 3} {
		s.at(minute)
		s.sample(testCheck, collectionDimension)
		s.empty()
		s.at(minute + 1)
		s.sample(testCheck, testDim)
	}
	s.expect(kindFiring)
}

func TestGatedWindowResumesOnShortRestart(t *testing.T) {
	s := gatedScenario(t)
	s.persist()
	for minute := range 4 {
		s.at(minute)
		if minute == 2 {
			s.start()
			s.sample(testCheck, testDim)
			s.empty()
			s.sample(testGate)
			s.empty()
			continue
		}
		s.sample(testGate)
		s.sample(testCheck, testDim)
		if minute < 3 {
			s.empty()
		}
	}
	if got := s.expect(kindFiring).i.Collection; got != testCheck {
		t.Fatal(got)
	}
}

func TestMatureUndeliveredWindowExpiresOnLongRestart(t *testing.T) {
	s := newScenario(t, collection(testCheck, 3*time.Minute, 0, 2))
	s.persist()
	for minute := range 4 {
		s.at(minute)
		s.sample(testCheck, testDim)
		s.tick()
	}
	s.expect(kindFiring)
	s.at(15)
	s.start()
	s.sample(testCheck, testDim)
	s.empty()
	s.at(18)
	s.sample(testCheck, testDim)
	s.expect(kindFiring)
}

func TestGateIgnoresSilentDimensionsAndMutedItems(t *testing.T) {
	s := gatedScenario(t)
	s.specs[0].Policy.Dimensions = map[string]config.DimensionOverride{
		"robustness": {Notify: config.NotifyNone},
	}
	s.cfg.Mute = []config.Mute{{
		Item: testGate + "/*", Until: monday.Add(time.Hour), Reason: "test",
	}}
	s.start()
	for minute := range 4 {
		s.at(minute)
		s.send(
			sample(testGate, "", s.now, s.now, "robustness"),
			sample(testGate, "namespace/other", s.now, s.now, testDim),
		)
		s.sample(testCheck, testDim)
		if minute < 3 {
			s.empty()
		}
	}
	if got := s.expect(kindFiring).i.Collection; got != testCheck {
		t.Fatal(got)
	}
}

func TestStaleGatesRecordFlappingTransitions(t *testing.T) {
	s := gatedScenario(t)
	for _, minute := range []int{0, 5, 10, 15} {
		s.at(minute)
		if minute > 0 {
			s.tick()
			s.now = s.now.Add(time.Second)
		}
		s.sample(testGate)
	}
	if m := s.expect(kindFiring); m.i.Collection != testGate || m.i.Reason != flappingReason {
		t.Fatal(m.i)
	}
}

func TestSelfTestRequiresFiringCandidate(t *testing.T) {
	s := newScenario(t)
	c := s.e.collections[SelfTestCollection]
	c.Policy.Failure.Notify = config.NotifyNone
	for minute := range 47 {
		s.at(minute)
		var failures []string
		if minute/15%2 == 0 {
			failures = []string{testDim}
		}
		s.send(sample(SelfTestCollection, SelfTestItem, s.now, s.now, failures...))
		s.tick()
	}
	if s.e.SelfTestOK(s.now) {
		t.Fatal("self-test passed with firing disabled")
	}
}

func TestIncidentUpdatePreservesUnknownFields(t *testing.T) {
	s := newScenario(t, collection(testCheck, 0, 0, 1))
	s.persist()
	s.send(sample(testCheck, "b", s.now, s.now, testDim))
	i := s.expect(kindFiring).i
	var fields map[string]json.RawMessage
	raw, err := json.Marshal(i)
	if err != nil || json.Unmarshal(raw, &fields) != nil {
		t.Fatal("could not encode incident", err)
	}
	fields["future"] = json.RawMessage(`{"metadata":"extra"}`)
	fields["failures"] = json.RawMessage(
		`[{"dimension":"health","reason":"unavailable","items":["b"],"futureDetail":"keep"}]`,
	)
	fields["real"] = json.RawMessage(`{"level":0,"futureAck":"keep"}`)
	raw, err = json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.db.WriteAlerts(t.Context(), store.AlertWrite{Incidents: []store.Incident{{
		ID: i.ID, Collection: testCheck, Active: true, Document: raw,
	}}}); err != nil {
		t.Fatal(err)
	}
	s.at(1)
	s.start()
	s.send(
		sample(testCheck, "a", s.now, s.now, testDim),
		sample(testCheck, "b", s.now, s.now, testDim),
	)
	s.tick()
	rows, err := s.db.ActiveIncidents(t.Context())
	if err != nil || len(rows) != 1 {
		t.Fatal(rows, err)
	}
	clear(fields)
	if err := json.Unmarshal(rows[0].Document, &fields); err != nil {
		t.Fatal(err)
	}
	wantFailures := `[{"dimension":"health","reason":"unavailable","items":["a"]},` +
		`{"dimension":"health","futureDetail":"keep","items":["b"],"reason":"unavailable"}]`
	if string(fields["future"]) != `{"metadata":"extra"}` ||
		!strings.Contains(string(fields["real"]), `"futureAck":"keep"`) ||
		string(fields["failures"]) != wantFailures {
		t.Fatal(fields)
	}
}

func TestShadowRecordsKindForEachIncident(t *testing.T) {
	s := newScenario(t, collection("a", 0, 0, 1), collection("b", 0, 0, 1))
	s.cfg.Mode = config.ModeShadow
	s.persist()
	s.sample("a", testDim)
	s.tick()
	s.at(1)
	s.sample("a")
	s.sample("b", testDim)
	s.tick()
	rows, err := s.db.Notifications(t.Context(), 0, 10)
	if err != nil || len(rows) != 3 || rows[1].Kind != kindFiring ||
		rows[2].Kind != kindResolved || !slices.Equal(rows[0].IncidentIDs, rows[2].IncidentIDs) {
		t.Fatal(rows, err)
	}
}

func TestMutedGateStillSuppressesDependents(t *testing.T) {
	s := gatedScenario(t)
	s.cfg.Mute = []config.Mute{{
		Item: testGate, Until: monday.Add(time.Hour), Reason: "test",
	}}
	s.start()
	for minute := range 4 {
		s.at(minute)
		s.send(sample(testGate, "ns/thing", s.now, s.now, testDim))
		s.sample(testCheck, testDim)
	}
	s.empty()
	incident := s.e.collections[testCheck].subject("").current
	if incident.Suppression.Gate != testGate {
		t.Fatal(incident)
	}
}

func TestFlushPersistsLastSampleAfterContextCancellation(t *testing.T) {
	s := newScenario(t, collection(testCheck, 0, 0, 1))
	s.persist()
	s.sample(testCheck, testDim)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	s.e.Flush(ctx)
	rows, err := s.db.ActiveIncidents(t.Context())
	if err != nil || len(rows) != 1 {
		t.Fatal(rows, err)
	}
}
