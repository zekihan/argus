package alert

import (
	"bytes"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/zekihan/go-commons/metrics"

	"github.com/zekihan/argus/internal/config"
	"github.com/zekihan/argus/internal/notify/telegram"
	"github.com/zekihan/argus/internal/result"
	"github.com/zekihan/argus/internal/store"
)

func TestLatestWeeklyBoundaries(t *testing.T) {
	for _, test := range []struct {
		offset time.Duration
		want   time.Time
	}{
		{-7 * time.Hour, monday.AddDate(0, 0, -7)},
		{-time.Second, monday.AddDate(0, 0, -7)},
		{0, monday},
		{7*24*time.Hour - 6*time.Hour - time.Minute, monday},
		{7*24*time.Hour + time.Nanosecond, monday.AddDate(0, 0, 7)},
	} {
		got := latestWeekly(monday.Add(test.offset), config.WeeklyTest{})
		if !got.Equal(test.want) {
			t.Fatal(test.offset, got, test.want)
		}
	}
}

func TestShadowTestNoticesRotateCredentialsAndCatchUp(t *testing.T) {
	s := newScenario(t, collection(testCheck, 0, 0, 1))
	s.cfg.Mode = config.ModeShadow
	s.now = s.now.Add(2 * time.Hour)
	s.persist()
	bot := newFakeBot(t)
	s.delivery(bot.client, true)
	s.e.checkCredentials()
	s.e.checkChat(t.Context())
	status, _ := s.e.NotifierStatus(s.now)
	if !status.Healthy || status.Delivery != string(telegram.Pending) {
		t.Fatal(status)
	}
	s.tick()
	parts := s.storedOutbox()
	assertTestNotices(t, parts)
	s.e.drainOutbox(t.Context())
	if len(bot.sent()) != 2 {
		t.Fatal(bot.sent())
	}
	assertSendSurvivesRestart(t, s, bot)
	assertCredentialRotation(t, s, bot)
}

func assertTestNotices(t *testing.T, parts []store.OutboxPart) {
	t.Helper()
	if len(parts) != 2 || parts[0].Kind != kindSetup || parts[1].Kind != kindWeekly ||
		!parts[0].Quiet || !parts[1].Quiet || !strings.Contains(parts[1].Text, deliveryVersion) {
		t.Fatal(parts)
	}
}

func assertSendSurvivesRestart(t *testing.T, s *scenario, bot *fakeBotAPI) {
	t.Helper()
	meta, err := s.db.AlertMeta(t.Context())
	if err != nil || meta[store.TelegramKey] == "" || meta[store.TelegramHash] == "" ||
		meta[store.WeeklyMessage] != monday.Format(time.RFC3339Nano) ||
		meta[store.LastSuccessfulSend] != s.now.Format(time.RFC3339Nano) {
		t.Fatal("missing or invalid alert metadata", err)
	}
	s.now = s.now.Add(time.Hour)
	s.start()
	s.delivery(bot.client, true)
	s.e.checkCredentials()
	s.tick()
	status, _ := s.e.NotifierStatus(s.now)
	if status.Delivery != string(telegram.Fresh) || len(s.storedOutbox()) != 0 {
		t.Fatal(status)
	}
}

func assertCredentialRotation(t *testing.T, s *scenario, bot *fakeBotAPI) {
	t.Helper()
	if err := os.WriteFile(bot.tokenFile, []byte(rotatedFakeToken), 0o600); err != nil {
		t.Fatal(err)
	}
	// The real client bounds credential reads to once a second.
	<-time.After(time.Second)
	s.e.checkCredentials()
	s.tick()
	parts := s.storedOutbox()
	if len(parts) != 1 || parts[0].Kind != kindSetup || !s.sendOne() {
		t.Fatal(parts)
	}
	calls := bot.sent()
	if len(calls) != 3 || calls[2].Token != rotatedFakeToken {
		t.Fatal("rotated credential did not send the setup message")
	}
}

func TestNotifierHealthAndWatchdog(t *testing.T) {
	s := newScenario(t, collection(testCheck, 0, 0, 1))
	s.persist()
	bot := newFakeBot(t)
	s.delivery(bot.client, false)
	s.e.checkCredentials()
	s.e.checkChat(t.Context())
	s.tick()
	if !s.e.Watchdog(s.now, s.now) {
		t.Fatal("fresh watchdog should accept pending real-send status")
	}

	bot.enqueue(botReply{status: http.StatusForbidden})
	if !s.sendOne() {
		t.Fatal("missing setup request")
	}
	s.e.checkChat(t.Context())
	status, _ := s.e.NotifierStatus(s.now)
	if status.Chat != string(telegram.ChatRejected) || s.e.Watchdog(s.now, s.now) {
		t.Fatal(status)
	}
	s.now = s.now.Add(time.Second)
	if !s.sendOne() {
		t.Fatal("setup did not retry")
	}
	if status, _ = s.e.NotifierStatus(s.now); !status.Healthy || status.Delivery != result.OK {
		t.Fatal(status)
	}
	assertWatchdogBounds(t, s)
}

func assertWatchdogBounds(t *testing.T, s *scenario) {
	t.Helper()
	if s.e.Watchdog(s.now, s.now.Add(-time.Minute-time.Second)) {
		t.Fatal("stalled scheduler passed")
	}
	s.now = s.now.Add(9 * 24 * time.Hour)
	s.e.checkChat(t.Context())
	if status, _ := s.e.NotifierStatus(s.now); status.Delivery != string(telegram.Stale) ||
		status.Healthy {
		t.Fatal(status)
	}
}

func TestAllOffSkipsNotifierAndTestMessages(t *testing.T) {
	s := newScenario(t, collection(testCheck, 0, 0, 1))
	s.cfg.Mode = config.ModeOff
	s.persist()
	bot := newFakeBot(t)
	s.delivery(bot.client, true)
	s.sample(testCheck, testDim)
	if err := s.db.Prune(t.Context(), s.now); err != nil {
		t.Fatal(err)
	}
	s.tick()
	if !s.e.Watchdog(s.now, s.now) || s.sendOne() || len(s.storedOutbox()) != 0 {
		t.Fatal("off mode required the notifier or created an outbox row")
	}
	if _, enabled := s.e.NotifierStatus(s.now); enabled {
		t.Fatal("off mode enabled notifier status")
	}
}

func TestWatchdogCannotUseRestoredSelfTest(t *testing.T) {
	s := newScenario(t)
	s.cfg.Mode = config.ModeOff
	s.persist()
	data := []byte(`{"key":{"collection":"argus","item":"selftest"},"id":123,"state":"firing"}`)
	if err := s.db.WriteAlerts(t.Context(), store.AlertWrite{Incidents: []store.Incident{{
		ID: 123, Collection: SelfTestCollection, Item: SelfTestItem, Active: true, Document: data,
	}}}); err != nil {
		t.Fatal(err)
	}
	s.start()
	for minute := range 47 {
		s.at(minute)
		s.send(sample(SelfTestCollection, SelfTestItem, s.now, s.now))
		s.tick()
	}
	if s.e.SelfTestOK(s.now) || s.e.Watchdog(s.now, s.now) {
		t.Fatal("a restored firing state stood in for a working evaluator")
	}
}

func TestNotifierRejectsAgedOutbox(t *testing.T) {
	s := newScenario(t, collection(testCheck, 0, 0, 1))
	s.persist()
	bot := newFakeBot(t)
	s.delivery(bot.client, false)
	s.e.checkCredentials()
	s.e.checkChat(t.Context())
	s.sample(testCheck, testDim)
	s.tick()

	s.now = s.now.Add(maxUndelivered)
	if status, _ := s.e.NotifierStatus(s.now); !status.Healthy {
		t.Fatal(status)
	}
	s.now = s.now.Add(time.Second)
	if status, _ := s.e.NotifierStatus(s.now); status.Healthy || status.Reason() != "outbox_stale" {
		t.Fatal(status)
	}
}

func notifierScenario(t *testing.T) (*scenario, *fakeBotAPI) {
	t.Helper()
	s := newScenario(t, collection(testCheck, 0, 0, 1))
	s.persist()
	s.e.metrics = metrics.New()
	bot := newFakeBot(t)
	s.delivery(bot.client, false)
	s.e.checkCredentials()
	s.e.checkChat(t.Context())
	s.tick()
	if !s.sendOne() {
		t.Fatal("missing setup request")
	}
	return s, bot
}

func TestNotifierLogsChatCheckCode(t *testing.T) {
	s, bot := notifierScenario(t)
	var logs bytes.Buffer
	s.e.logger = slog.New(slog.NewTextHandler(&logs, nil))
	bot.setChat(botReply{status: http.StatusBadGateway, body: "upstream detail"})
	s.e.checkChat(t.Context())
	if strings.Count(logs.String(), "code=unavailable") != 1 ||
		strings.Contains(logs.String(), "upstream detail") {
		t.Fatal(logs.String())
	}
}
