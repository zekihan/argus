package alert

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zekihan/argus/internal/config"
	"github.com/zekihan/argus/internal/store"
)

const (
	recoveredItem = "recovered-item"
	unknownItem   = "unsampled-item"
)

func TestPromotionWaitsForFreshSamplesAndAcknowledgesPerPart(t *testing.T) {
	spec := collection(testCheck, 0, 0, 1)
	spec.Unit = config.UnitItem
	s := newScenario(t, spec)
	s.cfg.Mode = config.ModeShadow
	s.persist()
	bot := newFakeBot(t)
	s.delivery(bot.client, false)
	affected := longItemSamples(testCheck, 45, s.now)
	s.send(affected...)
	s.send(
		sample(testCheck, recoveredItem, s.now, s.now, testDim),
		sample(testCheck, unknownItem, s.now, s.now, testDim),
	)
	s.tick()
	s.cfg.Mode = config.ModeOn
	s.at(1)
	s.start()
	s.delivery(bot.client, false)
	assertPromotionStarts(t, s, bot)

	s.send(longItemSamples(testCheck, 45, s.now)...)
	s.send(sample(testCheck, recoveredItem, s.now, s.now))
	s.at(2)
	s.tick()
	if parts := s.storedOutbox(); len(parts) != 1 || parts[0].Kind != kindResolved {
		t.Fatal("promotion did not wait for unsampled incident", parts)
	}
	if !s.sendOne() {
		t.Fatal("delivery test recovery missing")
	}
	s.at(3)
	s.tick()
	parts := s.storedOutbox()
	assertPromotionContents(t, parts)
	assertPromotionAcks(t, s, bot, parts)
}

func assertPromotionStarts(t *testing.T, s *scenario, bot *fakeBotAPI) {
	t.Helper()
	if !slices.Equal(s.queued, []string{testCheck}) {
		t.Fatal(s.queued)
	}
	s.tick()
	parts := s.storedOutbox()
	if len(parts) != 1 || !strings.Contains(parts[0].Text, "argus/delivery-test") {
		t.Fatal(parts)
	}
	if !s.sendOne() || len(bot.sent()) != 1 {
		t.Fatal("delivery test did not send immediately")
	}
}

func assertPromotionContents(t *testing.T, parts []store.OutboxPart) {
	t.Helper()
	if len(parts) < 2 {
		t.Fatal("promotion did not split")
	}
	var all strings.Builder
	for _, part := range parts {
		if part.Kind != kindPromotion {
			t.Fatal("unexpected part", part.Kind)
		}
		all.WriteString(part.Text)
	}
	text := all.String()
	if !strings.Contains(text, "45 incidents firing, 1 unknown") ||
		!strings.Contains(text, unknownItem+": unknown") ||
		strings.Contains(text, recoveredItem) {
		t.Fatal(text)
	}
}

func assertPromotionAcks(t *testing.T, s *scenario, bot *fakeBotAPI, parts []store.OutboxPart) {
	t.Helper()
	reject := botReply{
		status: http.StatusBadRequest, body: `{"ok":false,"description":"parse error"}`,
	}
	bot.enqueue(reject, reject)
	for range 2 {
		if !s.sendOne() {
			t.Fatal("promotion parts not attempted")
		}
	}
	for _, id := range parts[0].IncidentIDs {
		if s.e.incidents[id].Real.Level != none {
			t.Fatal("rejected promotion marked an incident delivered", id)
		}
	}
	for _, id := range parts[1].IncidentIDs {
		if s.e.incidents[id].Real.Level != page {
			t.Fatal("successful promotion part did not deliver", id)
		}
	}
	s.tick()
	for _, id := range parts[0].IncidentIDs {
		p := s.e.delivery.parts[s.e.delivery.pending[id]]
		if p == nil || p.Kind != kindFiring {
			t.Fatal("rejected promotion did not requeue the incident normally", id)
		}
	}
	for _, i := range s.e.incidents {
		if i.Item == unknownItem && i.Real.Level != none {
			t.Fatal("unknown incident was marked delivered")
		}
	}
}

func TestPromotionKeepsStoredModeUntilEnqueued(t *testing.T) {
	s := newScenario(t, collection(testCheck, 0, 0, 1))
	s.cfg.Mode = config.ModeShadow
	s.persist()
	bot := newFakeBot(t)
	s.delivery(bot.client, false)
	s.sample(testCheck, testDim)
	s.tick()
	s.at(1)
	s.cfg.Mode = config.ModeOn
	s.start()
	s.delivery(bot.client, false)
	s.tick()
	requireMode(t, s, config.ModeShadow)

	s.at(2)
	s.start()
	s.delivery(bot.client, false)
	if !slices.Contains(s.queued, testCheck) || len(s.e.delivery.promotion.targets) != 1 {
		t.Fatal("promotion was lost on restart")
	}
	s.sample(testCheck, testDim)
	s.tick()
	requireMode(t, s, config.ModeOn)
}

func requireMode(t *testing.T, s *scenario, want string) {
	t.Helper()
	meta, err := s.db.AlertMeta(t.Context())
	if err != nil || meta[store.AlertModePrefix+testCheck] != want {
		t.Fatal(meta, err)
	}
}

func TestClosedResolutionSurvivesRestartBeforeBatch(t *testing.T) {
	s := newScenario(t, collection(testCheck, 0, 0, 1))
	s.cfg.GroupWaitSeconds = new(30)
	s.persist()
	bot := newFakeBot(t)
	s.delivery(bot.client, false)
	s.sample(testCheck, testDim)
	s.tick()
	s.now = s.now.Add(30 * time.Second)
	s.tick()
	if !s.sendOne() {
		t.Fatal("initial firing missing")
	}
	s.at(1)
	s.sample(testCheck)
	s.tick()
	if len(s.storedOutbox()) != 0 {
		t.Fatal("resolution bypassed batching")
	}
	s.now = s.now.Add(5 * time.Second)
	s.start()
	s.delivery(bot.client, false)
	s.tick()
	s.now = s.now.Add(30 * time.Second)
	s.tick()
	if !s.sendOne() {
		t.Fatal("closed incident's undelivered resolution was lost on restart")
	}
	if got := bot.sent(); len(got) != 2 || !strings.Contains(got[1].Text, "resolved: "+testCheck) {
		t.Fatal(got)
	}
	if active, err := s.db.ActiveIncidents(t.Context()); err != nil || len(active) != 0 {
		t.Fatal(active, err)
	}
}

func TestGatedPromotionWaitsForPostGateSample(t *testing.T) {
	s := gatedScenario(t)
	s.cfg.Mode = config.ModeShadow
	s.persist()
	bot := newFakeBot(t)
	s.delivery(bot.client, false)
	for minute := range 4 {
		s.at(minute)
		s.sample(testGate)
		s.sample(testCheck, testDim)
		s.tick()
	}
	// A shadow store written before gate generations were persisted.
	execScenarioSQL(t, s, `DELETE FROM meta WHERE key = 'alert.gate.apiserver'`)
	s.cfg.Mode = config.ModeOn
	s.at(4)
	s.start()
	s.delivery(bot.client, false)
	s.sample(testCheck, testDim)
	s.tick()
	if !s.sendOne() {
		t.Fatal("delivery test missing")
	}
	s.now = s.now.Add(time.Second)
	s.sample(testGate)
	s.tick()
	if parts := s.storedOutbox(); len(parts) != 0 {
		t.Fatal("promotion used a sample from before the gate was ready", parts)
	}
	s.now = s.now.Add(time.Second)
	s.sample(testCheck, testDim)
	s.tick()
	parts := s.storedOutbox()
	if len(parts) != 1 || parts[0].Kind != kindPromotion ||
		!strings.Contains(parts[0].Text, "1 incidents firing") ||
		!strings.Contains(parts[0].Text, testCheck) {
		t.Fatal(parts)
	}
	if !s.sendOne() || s.e.collections[testCheck].subject("").current.Real.Level != page {
		t.Fatal("promotion did not deliver the gated incident")
	}
}

func startGatedPromotion(t *testing.T) (*scenario, int64) {
	t.Helper()
	s := gatedScenario(t)
	s.cfg.Mode = config.ModeShadow
	s.persist()
	bot := newFakeBot(t)
	s.delivery(bot.client, false)
	for minute := range 4 {
		s.at(minute)
		s.sample(testGate)
		s.sample(testCheck, testDim)
		s.tick()
	}
	id := s.e.collections[testCheck].subject("").current.ID
	s.cfg.Mode = config.ModeOn
	s.at(4)
	s.start()
	s.delivery(bot.client, false)
	s.tick()
	if !s.sendOne() {
		t.Fatal("delivery test missing")
	}
	return s, id
}

func TestPromotionSuppressesTargetWhileGateIsDown(t *testing.T) {
	s, id := startGatedPromotion(t)
	for sec := 10; sec <= 120; sec += 10 {
		s.now = monday.Add(4*time.Minute + time.Duration(sec)*time.Second)
		if sec%60 == 10 {
			s.sample(testGate, testDim)
			s.sample(testCheck, collectionDimension)
		}
		s.tick()
	}
	assertPromotionWithoutTarget(t, s, id)
	if i := s.e.incidents[id]; i.Suppression.Gate != testGate || i.Real.Level != none {
		t.Fatal(i)
	}
}

func TestPromotionRestartsTargetWindowAfterGateFlap(t *testing.T) {
	s, id := startGatedPromotion(t)
	s.now = s.now.Add(10 * time.Second)
	s.sample(testGate, testDim)
	s.tick()
	s.now = s.now.Add(30 * time.Second)
	s.sample(testGate)
	s.tick()
	s.now = s.now.Add(10 * time.Second)
	s.sample(testCheck, testDim)
	s.tick()
	assertPromotionWithoutTarget(t, s, id)

	for minute := 1; minute <= 3; minute++ {
		s.now = s.now.Add(time.Minute)
		s.sample(testGate)
		s.sample(testCheck, testDim)
		s.tick()
		part := s.e.delivery.parts[s.e.delivery.pending[id]]
		if minute < 3 && part != nil || minute == 3 && (part == nil || part.Kind != kindFiring) {
			t.Fatal(minute, part)
		}
	}
}

func assertPromotionWithoutTarget(t *testing.T, s *scenario, id int64) {
	t.Helper()
	var completed bool
	for _, p := range s.storedOutbox() {
		completed = completed || p.Kind == kindPromotion
		if slices.Contains(p.IncidentIDs, id) {
			t.Fatalf("dependent paged before its gate and window qualified: %s", p.Text)
		}
	}
	if !completed {
		t.Fatal("promotion did not complete")
	}
}

func TestGatedFiringRestartsWithinGroupWait(t *testing.T) {
	s := gatedScenario(t)
	s.cfg.GroupWaitSeconds = new(30)
	s.persist()
	bot := newFakeBot(t)
	s.delivery(bot.client, false)
	for minute := range 4 {
		s.at(minute)
		s.sample(testGate)
		s.sample(testCheck, testDim)
		s.tick()
	}
	s.now = s.now.Add(5 * time.Second)
	s.start()
	s.delivery(bot.client, false)
	s.sample(testGate)
	s.sample(testCheck, testDim)
	s.tick()
	s.now = s.now.Add(30 * time.Second)
	s.tick()
	if !s.sendOne() || !strings.Contains(bot.sent()[0].Text, testCheck) {
		t.Fatal("gated page waited for a new failure window")
	}
}

func TestIndependentFiringRestartsWithinGroupWait(t *testing.T) {
	s := newScenario(t, collection(testCheck, 0, 0, 1))
	s.cfg.GroupWaitSeconds = new(30)
	s.persist()
	bot := newFakeBot(t)
	s.delivery(bot.client, false)
	s.sample(testCheck, testDim)
	s.tick()
	s.now = s.now.Add(20 * time.Second)
	s.tick()
	if len(s.storedOutbox()) != 0 {
		t.Fatal("firing queued before group wait elapsed")
	}
	s.at(1)
	s.start()
	s.delivery(bot.client, false)
	s.sample(testCheck, testDim)
	s.tick()
	s.now = s.now.Add(30 * time.Second)
	s.tick()
	if !s.sendOne() || !strings.Contains(bot.sent()[0].Text, testCheck) {
		t.Fatal("pending firing lost on restart")
	}
}

func TestRebuiltPromotionRetainsTitleAndUnknownSubjects(t *testing.T) {
	spec := collection(testCheck, 0, 0, 1)
	spec.Unit = config.UnitItem
	s := newScenario(t, spec)
	s.cfg.Mode, s.cfg.Source = config.ModeShadow, "cluster-1"
	s.persist()
	bot := newFakeBot(t)
	s.delivery(bot.client, false)
	s.send(sample(testCheck, "a", s.now, s.now, testDim),
		sample(testCheck, "b", s.now, s.now, testDim),
		sample(testCheck, unknownItem, s.now, s.now, testDim))
	s.tick()
	s.cfg.Mode = config.ModeOn
	s.at(1)
	s.start()
	s.delivery(bot.client, false)
	s.send(sample(testCheck, "a", s.now, s.now, testDim),
		sample(testCheck, "b", s.now, s.now, testDim))
	s.at(3)
	s.tick()
	s.now = s.now.Add(time.Second)
	s.send(sample(testCheck, "a", s.now, s.now))
	s.tick()
	for _, part := range s.storedOutbox() {
		if part.Kind != kindPromotion {
			continue
		}
		for _, fragment := range []string{
			"alerting enabled, 1 incidents firing, 1 unknown · cluster-1",
			unknownItem + ": unknown", testCheck + "/a: down",
		} {
			if !strings.Contains(part.Text, fragment) {
				t.Fatalf("missing %q in %q", fragment, part.Text)
			}
		}
		return
	}
	t.Fatal("rebuilt promotion part missing")
}
