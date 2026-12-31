package alert

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zekihan/argus/internal/config"
	"github.com/zekihan/argus/internal/notify/telegram"
	"github.com/zekihan/argus/internal/store"
)

const (
	fakeToken        = "123:synthetic_argus_test"
	rotatedFakeToken = "123:synthetic_argus_rotated"
	deliveryVersion  = "test-version"
	sendPath         = "sendMessage"
)

type botReply struct {
	status int
	body   string
	wait   func()
}

type botCall struct {
	Token string
	Text  string
	Quiet bool
}

type fakeBotAPI struct {
	client    *telegram.Client
	tokenFile string

	mu      sync.Mutex
	calls   []botCall
	replies []botReply
	chat    botReply
}

func newFakeBot(t *testing.T) *fakeBotAPI {
	t.Helper()
	dir := t.TempDir()
	bot := &fakeBotAPI{tokenFile: filepath.Join(dir, "token")}
	chatFile := filepath.Join(dir, "chat")
	if err := os.WriteFile(bot.tokenFile, []byte(fakeToken), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(chatFile, []byte("42"), 0o600); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(bot.serve))
	t.Cleanup(server.Close)
	target, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	transport := server.Client().Transport
	bot.client = telegram.NewWithTransport(
		bot.tokenFile,
		chatFile,
		rewriteTransport{target, transport},
	)
	return bot
}

type rewriteTransport struct {
	target *url.URL
	base   http.RoundTripper
}

func (tr rewriteTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	clone := request.Clone(request.Context())
	clone.URL.Scheme, clone.URL.Host, clone.Host = tr.target.Scheme, tr.target.Host, tr.target.Host
	return tr.base.RoundTrip(clone)
}

func (b *fakeBotAPI) serve(w http.ResponseWriter, r *http.Request) {
	token, method, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/bot"), "/")
	b.mu.Lock()
	var reply botReply
	switch method {
	case sendPath:
		var data struct {
			Text  string `json:"text"`
			Quiet bool   `json:"disable_notification"`
		}
		if err := json.NewDecoder(r.Body).Decode(&data); err != nil {
			b.mu.Unlock()
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		b.calls = append(b.calls, botCall{token, data.Text, data.Quiet})
		reply = botReply{body: `{"ok":true,"result":{"message_id":1}}`}
		if len(b.replies) > 0 {
			reply, b.replies = b.replies[0], b.replies[1:]
		}
	case "getMe":
		reply.body = `{"ok":true,"result":{"id":123}}`
	case "getChat":
		reply = b.chat
		if reply.body == "" {
			reply.body = `{"ok":true,"result":{"type":"private"}}`
		}
	default:
		reply.status = http.StatusNotFound
	}
	b.mu.Unlock()
	if reply.wait != nil {
		reply.wait()
	}
	if reply.status != 0 {
		w.WriteHeader(reply.status)
	}
	_, _ = io.WriteString(w, reply.body)
}

func (b *fakeBotAPI) enqueue(replies ...botReply) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.replies = append(b.replies, replies...)
}

func (b *fakeBotAPI) setChat(reply botReply) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.chat = reply
}

func (b *fakeBotAPI) sent() []botCall {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.calls)
}

func (s *scenario) delivery(bot Notifier, scheduleTests bool) {
	s.t.Helper()
	s.e.StartDelivery(s.t.Context(), bot, deliveryVersion)
	if !scheduleTests {
		s.e.delivery.tests.lastWeekly = latestWeekly(s.now, s.cfg.WeeklyTest)
	}
}

func (s *scenario) sendOne() bool {
	s.t.Helper()
	return s.e.sendOne(s.t.Context(), s.now)
}

func (s *scenario) storedOutbox() []store.OutboxPart {
	s.t.Helper()
	parts, err := s.db.Outbox(s.t.Context())
	if err != nil {
		s.t.Fatal(err)
	}
	return parts
}

func TestOutboxSurvivesCrashesBeforeSendAndBeforeAck(t *testing.T) {
	s := newScenario(t, collection(testCheck, 0, 0, 1))
	s.persist()
	bot := newFakeBot(t)
	s.delivery(bot.client, false)
	s.sample(testCheck, testDim)
	s.tick()
	before := s.storedOutbox()
	if len(before) != 1 || len(before[0].IncidentIDs) != 1 {
		t.Fatal(before)
	}
	s.at(1)
	s.start()
	s.delivery(bot.client, false)
	part := s.e.claim(t.Context(), s.now)
	if part == nil || part.ID != before[0].ID {
		t.Fatal(part, before)
	}
	outcome := bot.client.Send(t.Context(), telegram.Part{Text: part.Text}, part.Quiet)
	if outcome.Code != telegram.OK {
		t.Fatal(outcome)
	}

	s.at(2)
	s.start()
	s.delivery(bot.client, false)
	if !s.sendOne() || len(s.storedOutbox()) != 0 {
		t.Fatal("replay was not acknowledged")
	}
	sends := bot.sent()
	if len(sends) != 2 || sends[0].Text != sends[1].Text ||
		!strings.Contains(sends[0].Text, "since 06:00") {
		t.Fatal(sends)
	}
	i := s.e.collections[testCheck].subject("").current
	if i.Real.Level != page || i.Real.Error {
		t.Fatal(i.Real)
	}
}

func TestRecoveryDuringInFlightSend(t *testing.T) {
	for _, outcome := range []string{"success", "retry"} {
		t.Run(outcome, func(t *testing.T) {
			s := newScenario(t, collection(testCheck, 0, 0, 1))
			s.persist()
			bot := newFakeBot(t)
			s.delivery(bot.client, false)
			assertInFlightRecovery(t, s, bot, outcome)
		})
	}
}

func assertInFlightRecovery(t *testing.T, s *scenario, bot *fakeBotAPI, outcome string) {
	t.Helper()
	s.sample(testCheck, testDim)
	s.tick()
	original := s.storedOutbox()[0]
	started, release := make(chan struct{}), make(chan struct{})
	reply := botReply{
		body: `{"ok":true,"result":{"message_id":1}}`,
		wait: func() {
			close(started)
			<-release
		},
	}
	if outcome == "retry" {
		reply.status, reply.body = http.StatusBadGateway, `{"ok":false}`
	}
	bot.enqueue(reply)
	done := make(chan bool, 1)
	go func() { done <- s.sendOne() }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("send did not start")
	}
	s.at(1)
	s.sample(testCheck)
	s.tick()
	parts := s.storedOutbox()
	close(release)
	if !<-done || len(parts) != 1 || parts[0].ID != original.ID {
		t.Fatal("in-flight part changed", parts)
	}
	s.at(2)
	s.tick()
	if !s.sendOne() || len(s.storedOutbox()) != 0 {
		t.Fatal("recovery did not send")
	}
	sends := bot.sent()
	want := "resolved:"
	if outcome == "retry" {
		want = "down 06:00–06:01"
	}
	if len(sends) != 2 || !strings.Contains(sends[1].Text, want) {
		t.Fatal(sends)
	}
}

func TestStoreFailureDoesNotBlockAPIServerPage(t *testing.T) {
	spec := collection(testGate, 0, 0, 1)
	spec.Gate, spec.BuiltIn = testGate, true
	s := newScenario(t, spec)
	s.persist()
	raw, err := sql.Open("sqlite", s.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	_, err = raw.ExecContext(t.Context(), `CREATE TRIGGER write_failure BEFORE INSERT ON incidents
		BEGIN SELECT raise(FAIL, 'synthetic store error'); END;`)
	if err != nil {
		t.Fatal(err)
	}
	bot := newFakeBot(t)
	s.delivery(bot.client, false)
	s.sample(testGate, testDim)
	s.tick()
	assertMemoryPage(t, s)
	s.at(1)
	s.start()
	s.delivery(bot.client, false)
	s.sample(testGate, testDim)
	s.tick()
	assertMemoryPage(t, s)
	if calls := bot.sent(); len(calls) != 2 || !strings.Contains(calls[1].Text, testGate) {
		t.Fatal(calls)
	}
}

func assertMemoryPage(t *testing.T, s *scenario) {
	t.Helper()
	if len(s.storedOutbox()) != 0 || !s.sendOne() || s.db.Health().LastWrite != store.Unpersisted {
		t.Fatal("expected unpersisted page and failed store health")
	}
}

func TestRateLimitAndPermanentRejection(t *testing.T) {
	s := newScenario(t, collection(testCheck, 0, 0, 1))
	s.persist()
	bot := newFakeBot(t)
	s.delivery(bot.client, false)
	bot.enqueue(
		botReply{
			status: http.StatusTooManyRequests,
			body:   `{"ok":false,"error_code":429,"parameters":{"retry_after":90}}`,
		},
		botReply{status: http.StatusBadRequest, body: `{"ok":false,"description":"parse error"}`},
		botReply{status: http.StatusBadRequest, body: `{"ok":false,"description":"parse error"}`},
	)
	s.sample(testCheck, testDim)
	s.tick()
	if !s.sendOne() {
		t.Fatal("first send missing")
	}
	s.at(1)
	if s.sendOne() || len(s.storedOutbox()) != 1 {
		t.Fatal("retried before retry_after")
	}
	s.at(2)
	if !s.sendOne() || len(s.storedOutbox()) != 0 {
		t.Fatal("permanently rejected part remained queued")
	}
	i := s.e.collections[testCheck].subject("").current
	if !i.Real.Error || i.Real.Level != page || len(bot.sent()) != 3 {
		t.Fatal(i.Real, bot.sent())
	}
	s.tick()
	if s.sendOne() {
		t.Fatal("permanent rejection was reenqueued")
	}
}

func TestSplitPartAcknowledgementIsIndependent(t *testing.T) {
	spec := collection(testCheck, 0, 0, 1)
	spec.Unit = config.UnitItem
	s := newScenario(t, spec)
	s.persist()
	bot := newFakeBot(t)
	s.delivery(bot.client, false)
	subjects := longItemSamples(testCheck, 40, s.now)
	s.send(subjects...)
	s.tick()
	parts := s.storedOutbox()
	if len(parts) < 2 || len(parts[0].IncidentIDs) == len(subjects) {
		t.Fatal("expected split outbox")
	}
	if !s.sendOne() {
		t.Fatal("first part missing")
	}
	s.at(1)
	s.start()
	s.delivery(bot.client, false)
	for id, i := range s.e.incidents {
		want := slices.Contains(parts[0].IncidentIDs, id)
		if (i.Real.Level == page) != want {
			t.Fatal(i.ID, i.Real, want)
		}
	}
	rows := s.storedOutbox()
	if len(rows) != len(parts)-1 || rows[0].ID != parts[1].ID {
		t.Fatal("siblings were removed")
	}
}

func longItemSamples(route string, count int, at time.Time) []store.Sample {
	samples := make([]store.Sample, 0, count)
	for item := range count {
		name := fmt.Sprintf("item-%03d-", item) + strings.Repeat("a", 180)
		samples = append(samples, sample(route, name, at, at, testDim))
	}
	return samples
}

func TestOutboxOverflowRetainsEffectsAndPrefersQuietWork(t *testing.T) {
	spec := collection(testCheck, 0, 0, 1)
	spec.Unit = config.UnitItem
	s := newScenario(t, spec)
	s.persist()
	s.delivery(newFakeBot(t).client, false)
	s.send(longItemSamples(testCheck, store.MaxOutboxRows+1, s.now)...)
	d := s.e.delivery
	for _, i := range s.e.incidents {
		kind := kindFiring
		if strings.HasPrefix(i.Item, "item-199-") || strings.HasPrefix(i.Item, "item-200-") {
			kind = kindReminder
		}
		d.put(
			telegram.Part{Text: i.Item, IncidentIDs: []int64{i.ID}},
			[]effect{
				{ID: i.ID, Kind: kind, Next: Delivery{Level: page}},
			},
			kind,
			kind == kindReminder,
			s.now,
		)
	}
	s.tick()
	rows := s.storedOutbox()
	if len(rows) != store.MaxOutboxRows {
		t.Fatal(len(rows))
	}
	assertOverflow(t, s, rows)
}

func assertOverflow(t *testing.T, s *scenario, rows []store.OutboxPart) {
	t.Helper()
	summarized := 0
	for _, row := range rows {
		if row.Kind == kindReminder {
			t.Fatal("reminders were not collapsed first")
		}
		if row.Kind != kindOverflow {
			continue
		}
		summarized++
		if len(row.IncidentIDs) != 2 || !row.Quiet || !strings.Contains(row.Text, "2 incidents") {
			t.Fatal(row)
		}
		for _, id := range row.IncidentIDs {
			if s.e.delivery.pending[id] != row.ID {
				t.Fatal("overflow lost incident", id)
			}
		}
	}
	if summarized != 1 || len(s.e.delivery.pending) != store.MaxOutboxRows+1 {
		t.Fatal(summarized, len(s.e.delivery.pending))
	}
}

func (s *scenario) rateLimitNext(kind string) {
	s.t.Helper()
	part := s.e.claim(s.t.Context(), s.now)
	if part == nil || part.Kind != kind {
		s.t.Fatalf("wanted queued %s, got %+v", kind, part)
	}
	s.e.finish(s.t.Context(), part, telegram.Outcome{
		Code: telegram.RateLimited, RetryAfter: 90 * time.Second,
	}, s.now)
}

func TestDelayedReminderYieldsToResolution(t *testing.T) {
	spec := collection(testCheck, 0, 0, 1)
	spec.Policy.Failure.Reminder = time.Minute
	s := newScenario(t, spec)
	s.persist()
	s.delivery(&loadNotifier{}, false)
	s.sample(testCheck, testDim)
	s.tick()
	if !s.sendOne() {
		t.Fatal("missing initial delivery")
	}
	s.at(1)
	s.sample(testCheck, testDim)
	s.tick()
	s.rateLimitNext(kindReminder)
	s.at(2)
	s.sample(testCheck)
	s.tick()
	s.at(3)
	part := s.e.claim(t.Context(), s.now)
	if part == nil || part.Kind != kindResolved || !strings.Contains(part.Text, "resolved:") {
		t.Fatalf("expected resolution after rate limit, got %+v", part)
	}
	s.e.finish(t.Context(), part, telegram.Outcome{Code: telegram.OK}, s.now)
	s.tick()
	if len(s.storedOutbox()) != 0 {
		t.Fatal("recovery left pending work")
	}
}

func TestMaintenanceStopsQueuedFiringBeforeRetry(t *testing.T) {
	for _, tick := range []bool{true, false} {
		t.Run(fmt.Sprintf("tick=%t", tick), func(t *testing.T) {
			s := newScenario(t, collection(testCheck, 0, 0, 1))
			s.cfg.Maintenance = []config.Maintenance{{
				Name: "work", Weekdays: []string{"mon"}, Start: "06:01", Minutes: 5,
			}}
			s.persist()
			s.delivery(&loadNotifier{}, false)
			s.sample(testCheck, testDim)
			s.tick()
			s.rateLimitNext(kindFiring)
			s.at(2)
			s.sample(testCheck, testDim)
			if tick {
				s.tick()
			}
			if p := s.e.claim(t.Context(), s.now); p != nil {
				t.Fatalf("claimed %s during maintenance", p.Kind)
			}
			s.at(6)
			s.sample(testCheck, testDim)
			s.tick()
			if p := s.e.claim(t.Context(), s.now); p == nil || p.Kind != kindFiring {
				t.Fatal("undelivered firing did not return when maintenance ended")
			}
		})
	}
}

func TestRecoveryInMaintenanceOnlyResolvesDeliveredIncidents(t *testing.T) {
	for _, delivered := range []bool{true, false} {
		t.Run(fmt.Sprintf("delivered=%t", delivered), func(t *testing.T) {
			s := newScenario(t, collection(testCheck, 0, 0, 1))
			s.cfg.Maintenance = []config.Maintenance{{
				Name: "work", Weekdays: []string{"mon"}, Start: "06:01", Minutes: 5,
			}}
			s.persist()
			s.delivery(&loadNotifier{}, false)
			s.sample(testCheck, testDim)
			s.tick()
			if delivered && !s.sendOne() {
				t.Fatal("missing delivery")
			}
			s.at(1)
			s.sample(testCheck)
			s.tick()
			p := s.e.claim(t.Context(), s.now)
			if delivered && (p == nil || p.Kind != kindResolved) {
				t.Fatal("maintenance blocked a resolution")
			}
			if !delivered && p != nil {
				t.Fatalf(
					"sent %s for an undelivered incident that recovered in maintenance",
					p.Kind,
				)
			}
		})
	}
}

func TestDelayedBatchDropsOnlyRecoveredReminder(t *testing.T) {
	spec := collection(testCheck, 0, 0, 1)
	spec.Unit = config.UnitItem
	spec.Policy.Failure.Reminder = time.Minute
	s := newScenario(t, spec)
	s.persist()
	s.delivery(&loadNotifier{}, false)
	for minute := range 2 {
		s.at(minute)
		s.send(
			sample(testCheck, "a", s.now, s.now, testDim),
			sample(testCheck, "b", s.now, s.now, testDim),
		)
		s.tick()
		if minute == 0 && !s.sendOne() {
			t.Fatal("missing initial delivery")
		}
	}
	s.rateLimitNext(kindReminder)
	s.at(2)
	s.send(sample(testCheck, "a", s.now, s.now))
	s.tick()
	s.at(3)
	first := s.e.claim(t.Context(), s.now)
	if first == nil || first.Kind != kindReminder || len(first.IncidentIDs) != 1 ||
		!strings.Contains(first.Text, "FIRING 1") || !strings.Contains(first.Text, "check/b:") ||
		strings.Contains(first.Text, "check/a:") {
		t.Fatalf("expected only b's reminder, got %+v", first)
	}
	s.e.finish(t.Context(), first, telegram.Outcome{Code: telegram.OK}, s.now)
	second := s.e.claim(t.Context(), s.now)
	if second == nil || second.Kind != kindResolved || !strings.Contains(second.Text, "check/a") {
		t.Fatalf("expected a's resolution, got %+v", second)
	}
}

func TestWANOutageCollapseKeepsBatchHeader(t *testing.T) {
	spec := collection(testCheck, 0, 0, 1)
	spec.Unit = config.UnitItem
	s := newScenario(t, spec)
	s.cfg.Source, s.cfg.StatusURL = "cluster-1", "https://status.example"
	s.cfg.RunbookURL = "https://docs.example/runbook"
	s.persist()
	bot := newFakeBot(t)
	bot.enqueue(botReply{status: http.StatusServiceUnavailable})
	s.delivery(bot.client, false)
	s.send(sample(testCheck, "a", s.now, s.now, testDim),
		sample(testCheck, "b", s.now, s.now, testDim))
	s.tick()
	if !s.sendOne() {
		t.Fatal("first send missing")
	}
	s.at(1)
	s.send(sample(testCheck, "a", s.now, s.now))
	s.tick()
	parts := s.storedOutbox()
	if len(parts) != 1 || !strings.Contains(parts[0].Text, "FIRING 1 · RESOLVED 1 · cluster-1") ||
		!strings.Contains(parts[0].Text, "check/a: down") ||
		strings.Count(parts[0].Text, "Next step: https://docs.example/runbook#check") != 1 ||
		!strings.Contains(parts[0].Text, s.cfg.StatusURL) {
		t.Fatal(parts)
	}
}

func TestUnknownOutboxEffectsReplayAsText(t *testing.T) {
	s := newScenario(t, collection(testCheck, 0, 0, 1))
	s.persist()
	part := store.OutboxPart{
		ID: 3, CreatedAt: s.now, Kind: "future", Text: "existing part",
		IncidentIDs: []int64{42}, Effects: json.RawMessage(`{}`),
	}
	if err := s.db.WriteAlerts(
		t.Context(),
		store.AlertWrite{Enqueue: []store.OutboxPart{part}},
	); err != nil {
		t.Fatal(err)
	}
	s.start()
	bot := newFakeBot(t)
	s.delivery(bot.client, false)
	if !s.sendOne() || len(s.storedOutbox()) != 0 || bot.sent()[0].Text != part.Text {
		t.Fatal(bot.sent())
	}
}

func TestMalformedOutboxIncidentIDsReplayAsText(t *testing.T) {
	s := newScenario(t, collection(testCheck, 0, 0, 1))
	s.persist()
	const corruptOutbox = `INSERT INTO outbox (id, created_at, kind, quiet, text, incident_ids, effects)
		VALUES (7, 0, 'future', 0, 'old part', '{"ids":[1]}', '[{"id":1,"kind":"firing"}]'),
		(8, 0, 'future', 0, 'mixed ids', '[42,"invalid"]', '[]'),
		(9, 0, 'future', 1, 'truncated ids', '[', '[]');
		INSERT INTO incidents (id, collection, item, active, document)
		VALUES (42, 'check', '', 0, 'not an incident');`
	execScenarioSQL(t, s, corruptOutbox)
	s.start()
	var logs bytes.Buffer
	s.e.logger = slog.New(slog.NewTextHandler(&logs, nil))
	bot := newFakeBot(t)
	s.delivery(bot.client, false)
	s.sample(testCheck, testDim)
	s.tick()
	for _, want := range []string{"old part", "mixed ids", "truncated ids", testCheck} {
		before := len(bot.sent())
		if !s.sendOne() || !strings.Contains(bot.sent()[before].Text, want) {
			t.Fatal(bot.sent())
		}
	}
	if parts := s.storedOutbox(); len(parts) != 0 {
		t.Fatal(parts)
	}
	if strings.Count(logs.String(), "code=invalid_outbox_incident_ids") != 3 {
		t.Fatal(logs.String())
	}
	rows, err := s.db.Notifications(t.Context(), 0, 10)
	if err != nil || len(rows) != 4 {
		t.Fatal(rows, err)
	}
	for _, row := range rows[:3] {
		if len(row.IncidentIDs) != 0 {
			t.Fatal(row)
		}
	}
}

func TestOutboxNoticesStayBoundedDuringStoreFailure(t *testing.T) {
	s := newScenario(t, collection(testCheck, 0, 0, 1))
	s.persist()
	execScenarioSQL(t, s, `CREATE TRIGGER write_failure BEFORE INSERT ON notifications
		BEGIN SELECT raise(FAIL, 'synthetic store error'); END;`)
	s.delivery(newFakeBot(t).client, false)
	s.sample(testCheck, testDim)
	s.tick()
	part := s.e.delivery.ordered()[0]
	for minute := range store.MaxOutboxRows + 2 {
		s.at(minute)
		s.e.finish(t.Context(), part, telegram.Outcome{Code: telegram.Unavailable}, s.now)
	}
	if notices := s.e.delivery.notices; len(notices) != store.MaxOutboxRows ||
		!notices[0].At.Equal(monday.Add(2*time.Minute)) ||
		!notices[len(notices)-1].At.Equal(s.now) ||
		s.db.Health().LastWrite != store.Unpersisted {
		t.Fatal("expected the most recent bounded notices during store failure", len(notices))
	}
	execScenarioSQL(t, s, "DROP TRIGGER write_failure")
	s.e.finish(t.Context(), part, telegram.Outcome{Code: telegram.OK}, s.now)
	if len(s.e.delivery.notices) != 0 || len(s.storedOutbox()) != 0 {
		t.Fatal("delivery writes did not flush after the store recovered")
	}
}

func TestUndeliveredFiringQueuesAfterMaintenance(t *testing.T) {
	s := newScenario(t, collection(testCheck, 0, 0, 1))
	s.cfg.GroupWaitSeconds = new(30)
	s.cfg.Maintenance = []config.Maintenance{{
		Name: "work", Weekdays: []string{"mon"}, Start: "06:00", Minutes: 10,
	}}
	s.persist()
	s.delivery(newFakeBot(t).client, false)
	s.at(1)
	s.sample(testCheck, testDim)
	s.tick()
	s.at(2)
	s.tick()
	if len(s.storedOutbox()) != 0 {
		t.Fatal("page queued inside maintenance")
	}
	s.at(10)
	s.sample(testCheck, testDim)
	s.tick()
	s.now = s.now.Add(30 * time.Second)
	s.tick()
	if parts := s.storedOutbox(); len(parts) != 1 || parts[0].Kind != kindFiring {
		t.Fatal(parts)
	}
}

func TestOutboxReadFailureDegradesNotifierAndRecovers(t *testing.T) {
	s := newScenario(t, collection(testCheck, 0, 0, 1))
	s.persist()
	execScenarioSQL(t, s, "ALTER TABLE outbox RENAME TO hidden_outbox")
	bot := newFakeBot(t)
	s.start()
	s.delivery(bot.client, false)
	status, enabled := s.e.NotifierStatus(s.now)
	if !enabled || status.Healthy || status.Reason() != outboxUnavailable {
		t.Fatal(status, enabled)
	}
	s.cfg.Mode = config.ModeOff
	s.start()
	s.delivery(bot.client, false)
	if _, enabled := s.e.NotifierStatus(s.now); enabled || s.e.delivery.health.outboxUnavailable {
		t.Fatal("disabled notifier read the outbox")
	}
	s.cfg.Mode = config.ModeOn
	s.start()
	s.delivery(bot.client, false)
	s.sample(testCheck, testDim)
	s.tick()
	execScenarioSQL(t, s, "ALTER TABLE hidden_outbox RENAME TO outbox")
	s.sendOne() // Retries the read before normal dispatch resumes.
	s.tick()
	if !s.sendOne() || !strings.Contains(bot.sent()[0].Text, testCheck) {
		t.Fatal("delivery did not recover")
	}
}

func TestRollbackOutboxDropsMissingAndCollapsesClosedIncident(t *testing.T) {
	spec := collection(testCheck, 0, 0, 1)
	spec.Unit = config.UnitItem
	s := newScenario(t, spec)
	s.persist()
	bot := newFakeBot(t)
	s.delivery(bot.client, false)
	s.send(sample(testCheck, "closed", s.now, s.now, testDim),
		sample(testCheck, "missing", s.now, s.now, testDim))
	s.tick()
	s.at(1)
	s.send(sample(testCheck, "closed", s.now, s.now))
	s.e.Flush(t.Context())
	execScenarioSQL(t, s, `UPDATE incidents SET active = 0 WHERE item = 'closed';
		DELETE FROM incidents WHERE item = 'missing'`)
	s.start()
	s.delivery(bot.client, false)
	if !s.sendOne() {
		t.Fatal("closed incident's downtime was not sent")
	}
	text := bot.sent()[0].Text
	if !strings.Contains(text, "check/closed: down") || strings.Contains(text, "check/missing") {
		t.Fatal(text)
	}
}

func TestCredentialChangeResetsSendBackoff(t *testing.T) {
	s := newScenario(t, collection(testCheck, 0, 0, 1))
	s.persist()
	bot := newFakeBot(t)
	s.delivery(bot.client, false)
	s.e.checkCredentials()
	s.e.delivery.tests.lastSetup = s.e.delivery.tests.fingerprint
	bot.enqueue(botReply{
		status: http.StatusTooManyRequests,
		body:   `{"ok":false,"error_code":429,"parameters":{"retry_after":90}}`,
	})
	s.sample(testCheck, testDim)
	s.tick()
	if !s.sendOne() || s.sendOne() {
		t.Fatal("rate limit did not back off")
	}
	if err := os.WriteFile(bot.tokenFile, []byte(rotatedFakeToken), 0o600); err != nil {
		t.Fatal(err)
	}
	<-time.After(time.Second)
	s.e.checkCredentials()
	if s.e.delivery.attempts != 0 || !s.sendOne() || bot.sent()[1].Token != rotatedFakeToken {
		t.Fatal("new credential inherited send backoff")
	}
}

func execScenarioSQL(t *testing.T, s *scenario, statement string) {
	t.Helper()
	db, err := sql.Open("sqlite", s.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(t.Context(), statement); err != nil {
		t.Fatal(err)
	}
}
