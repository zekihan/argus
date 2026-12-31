package alert

import (
	"slices"
	"testing"
	"time"

	"github.com/zekihan/argus/internal/config"
	"github.com/zekihan/argus/internal/store"
)

func (s *scenario) collect(items map[string]string, summary string) {
	samples := make([]store.Sample, 0, len(items))
	for item, reason := range items {
		value := sample(testCheck, item, s.now, s.now)
		switch reason {
		case "timeout", "missing":
			value = sample(testCheck, item, s.now, s.now, collectionDimension)
			value.Failures[collectionDimension] = reason
		case "stale":
			value = sample(testCheck, item, s.now, s.now, "freshness")
			value.Failures["freshness"] = reason
		}
		samples = append(samples, value)
	}
	health := sample(testCheck, "", s.now, s.now)
	if summary != "" {
		health = sample(testCheck, "", s.now, s.now, collectionDimension)
		health.Failures[collectionDimension] = summary
	}
	s.e.Observe(s.t.Context(), store.Batch{Samples: samples, Summaries: []store.Sample{health}})
}

func TestCollectionTimeoutEveryThird(t *testing.T) {
	for _, unit := range []string{config.UnitCollection, config.UnitItem} {
		t.Run(unit, func(t *testing.T) {
			spec := collection(testCheck, 5*time.Minute, 0, 2)
			spec.Unit = unit
			s := newScenario(t, spec)
			for minute := range 16 {
				s.at(minute)
				if minute%3 == 2 {
					s.collect(map[string]string{testItem: "timeout"}, "timeout")
					s.empty()
					continue
				}
				s.collect(map[string]string{testItem: "stale"}, "")
				for _, m := range s.messages() {
					if m.kind == kindFiring && m.i.Collection == testCheck &&
						len(m.i.Failures) == 1 && m.i.Failures[0].Dimension == "freshness" {
						if unit == config.UnitItem && m.i.Item != testItem {
							t.Fatal(m.i)
						}
						return
					}
				}
			}
			t.Fatal("freshness never fired within three policy windows")
		})
	}
}

func TestUpstreamCollectionPagingWindow(t *testing.T) {
	spec := collection(testCheck, 0, 0, 1)
	spec.Unit = config.UnitItem
	spec.Interval = 6 * time.Hour
	spec.MaxAge = 18 * time.Hour
	spec.Policy = (&config.Alerting{}).ResolvedPolicies()["upstream"]
	failed := map[string]string{testItem: "timeout"}
	passed := map[string]string{testItem: ""}

	t.Run("blip", func(t *testing.T) {
		s := newScenario(t, spec)
		s.collect(failed, "timeout")
		s.at(10)
		s.collect(failed, "timeout")
		s.empty()
		s.at(30)
		s.collect(passed, "")
		s.at(360)
		s.empty()
	})

	t.Run("continuous failure", func(t *testing.T) {
		s := newScenario(t, spec)
		s.collect(failed, "timeout")
		s.at(359)
		s.empty()
		s.at(360)
		s.empty()
		s.collect(failed, "timeout")
		m := s.expect(kindFiring)
		if m.quiet || m.i.Item != "" || len(m.i.Failures) != 1 ||
			m.i.Failures[0].Dimension != collectionDimension {
			t.Fatal(m.i)
		}
	})
}

func TestCollectorOutageDoesNotResolveItem(t *testing.T) {
	spec := collection(testCheck, 0, 5*time.Minute, 1)
	spec.Unit = config.UnitItem
	s := newScenario(t, spec)
	s.collect(map[string]string{testItem: "stale"}, "")
	m := s.expect(kindFiring)
	m.i.Real = m.next
	s.at(1)
	s.collect(map[string]string{testItem: ""}, "")
	pass := m.i.Passed
	for minute := 2; minute <= 10; minute++ {
		s.at(minute)
		s.collect(map[string]string{testItem: "timeout"}, "timeout")
		for _, notice := range s.messages() {
			if notice.i == m.i {
				t.Fatalf("item emitted %s during collector outage", notice.kind)
			}
		}
		if m.i.State != resolving || !m.i.Passed.Equal(pass) || !m.i.Last.Equal(s.now) {
			t.Fatal(m.i)
		}
	}
	s.at(11)
	s.collect(map[string]string{testItem: ""}, "")
	for _, notice := range s.messages() {
		if notice.i == m.i && notice.kind == kindResolved {
			return
		}
	}
	t.Fatal("item did not resolve after a confirmed pass")
}

func TestCollectorTimeoutCannotResumeAnExpiredItemWindow(t *testing.T) {
	spec := collection(testCheck, 3*time.Minute, 0, 2)
	spec.Unit, spec.Items = config.UnitItem, []string{testItem}
	for _, gap := range []int{3, 20} {
		t.Run((time.Duration(gap) * time.Minute).String(), func(t *testing.T) {
			s := newScenario(t, spec)
			s.persist()
			s.collect(map[string]string{testItem: "stale"}, "")
			s.empty()
			s.at(gap)
			s.start()
			s.collect(map[string]string{testItem: "timeout"}, "timeout")
			s.empty()
			s.at(gap + 1)
			s.collect(map[string]string{testItem: "stale"}, "")
			if gap > 10 {
				s.empty()
				s.at(gap + 4)
				s.collect(map[string]string{testItem: "stale"}, "")
			}
			if m := s.expect(kindFiring); m.i.Item != testItem {
				t.Fatal(m.i)
			}
		})
	}
}

func TestCollectorTimeoutCannotConfirmRestoredResolution(t *testing.T) {
	spec := collection(testCheck, 0, 5*time.Minute, 1)
	spec.Unit, spec.Items = config.UnitItem, []string{testItem}
	s := newScenario(t, spec)
	s.persist()
	s.collect(map[string]string{testItem: "stale"}, "")
	m := s.expect(kindFiring)
	m.i.Real = m.next
	s.e.mark(m.i)
	s.tick()
	s.at(1)
	s.collect(map[string]string{testItem: ""}, "")
	s.empty()
	s.at(20)
	s.start()
	s.collect(map[string]string{testItem: "timeout"}, "timeout")
	s.tick()
	for minute := 21; minute <= 26; minute++ {
		s.at(minute)
		s.collect(map[string]string{testItem: ""}, "")
		if minute < 26 {
			s.empty()
		}
	}
	if resolved := s.expect(kindResolved); resolved.i.ID != m.i.ID {
		t.Fatal(resolved.i)
	}
}

func TestMissingItemClearsOtherPendingWindows(t *testing.T) {
	s := newScenario(t, collection(testCheck, 30*time.Minute, 0, 2))
	for minute := range 10 {
		s.at(minute)
		s.collect(map[string]string{"a": "stale", "b": ""}, "")
	}
	for minute := 10; minute < 190; minute++ {
		s.at(minute)
		s.collect(map[string]string{"a": "", "b": "missing"}, "")
	}
	m := s.expect(kindFiring)
	m.i.Real = m.next
	if _, found := m.i.Windows["freshness"]; found {
		t.Fatal("freshness window survived passing samples")
	}
	s.at(190)
	s.collect(map[string]string{"a": "stale", "b": "missing"}, "")
	s.empty()
	if !slices.Equal(m.i.Items, []string{"b"}) || m.i.Windows["freshness"].EligibleCount != 1 {
		t.Fatal(m.i.Items, m.i.Windows)
	}
}

func TestMissingItemClearsRecoveredMatureDimension(t *testing.T) {
	s := newScenario(t, collection(testCheck, 2*time.Minute, 0, 2))
	for minute := range 4 {
		s.at(minute)
		s.collect(map[string]string{"a": "stale", "b": ""}, "")
	}
	m := s.expect(kindFiring)
	m.i.Real = m.next
	for minute := 4; minute < 64; minute++ {
		s.at(minute)
		s.collect(map[string]string{"a": "", "b": "missing"}, "")
		s.tick()
	}
	if len(m.i.Failures) != 1 || m.i.Failures[0].Reason != "missing" ||
		!slices.Equal(m.i.Items, []string{"b"}) {
		t.Fatal(m.i.Failures, m.i.Items)
	}
}

func TestDemotedDeliveredIncidentRetainsResolution(t *testing.T) {
	s := newScenario(t, collection(testCheck, 0, 0, 1))
	s.persist()
	s.sample(testCheck, testDim)
	m := s.expect(kindFiring)
	m.i.Real = m.next
	s.e.mark(m.i)
	s.tick()
	s.cfg.Mode = config.ModeShadow
	s.at(1)
	s.start()
	s.sample(testCheck)
	s.empty()
	active, err := s.db.ActiveIncidents(t.Context())
	if err != nil || len(active) != 1 || active[0].ID != m.i.ID {
		t.Fatal(active, err)
	}
	s.cfg.Mode = config.ModeOn
	s.now = s.now.Add(72 * time.Hour)
	s.start()
	if got := s.expect(kindResolved); got.i.ID != m.i.ID {
		t.Fatal(got.i)
	}
}
