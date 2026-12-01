package alert

import (
	"context"
	"log/slog"
	"time"

	"github.com/zekihan/argus/internal/notify/telegram"
	"github.com/zekihan/argus/internal/probe"
	"github.com/zekihan/argus/internal/result"
	"github.com/zekihan/argus/internal/store"
)

const (
	outboxUnavailable = "outbox_unavailable"
	chatEvery         = 5 * time.Minute
	maxChatAge        = chatEvery + time.Minute
	// A transient chat check failure is tolerated while the last successful check is within
	// this age, so a single missed check never takes the notifier down.
	maxChatOKAge   = 2*chatEvery + time.Minute
	maxUndelivered = 5 * time.Minute
)

type notifierHealth struct {
	chat              telegram.Observation
	last              telegram.Observation
	credentials       telegram.Code
	lastSuccess       time.Time
	chatOK            time.Time
	chatRejected      bool
	outboxUnavailable bool
}

type NotifierStatus struct {
	Outbox        string    `json:"outbox,omitempty"`
	Healthy       bool      `json:"healthy"`
	Delivery      string    `json:"delivery"`
	LastOutcome   string    `json:"lastOutcome"`
	LastSuccess   time.Time `json:"lastSuccessfulSend,omitzero"`
	OldestSeconds float64   `json:"oldestUndeliveredSeconds"`
	Chat          string    `json:"chat"`
	Token         string    `json:"token"`
}

func (s NotifierStatus) Reason() string {
	switch {
	case s.Outbox == outboxUnavailable:
		return s.Outbox
	case !result.Healthy(s.Token):
		return s.Token
	case s.OldestSeconds > maxUndelivered.Seconds():
		return "outbox_stale"
	case s.Delivery == string(telegram.Stale):
		return "delivery_stale"
	case !result.Healthy(s.Chat):
		return s.Chat
	default:
		return result.OK
	}
}

func (h *notifierHealth) restore(meta map[string]string) {
	h.lastSuccess = metaTime(meta[store.LastSuccessfulSend])
}

func (h *notifierHealth) sent(outcome telegram.Outcome, now time.Time) {
	h.last = telegram.Observation{Outcome: outcome, At: now}
	switch outcome.Code {
	case telegram.OK:
		h.lastSuccess, h.chatRejected = now, false
	case telegram.ChatRejected:
		h.chatRejected = true
	case telegram.InvalidFiles, telegram.InvalidFingerprintKey, telegram.RateLimited,
		telegram.Timeout, telegram.Unavailable, telegram.HTTP401, telegram.Rejected,
		telegram.NotMember, telegram.Restricted:
	default:
	}
}

func (e *Engine) RunChatChecks(ctx context.Context) {
	d := e.delivery
	if d == nil || !d.enabled {
		return
	}
	ticker := time.NewTicker(chatEvery)
	defer ticker.Stop()
	for ctx.Err() == nil {
		e.checkChat(ctx)
		select {
		case <-ctx.Done():
		case <-ticker.C:
		case <-d.chatWake:
		}
	}
}

func (e *Engine) checkChat(ctx context.Context) {
	d := e.delivery
	e.mu.Lock()
	fingerprint := d.tests.fingerprint
	e.mu.Unlock()
	outcome := d.bot.CheckChat(ctx)
	if outcome.Code != telegram.OK && ctx.Err() == nil {
		e.logger.WarnContext(ctx, "Notifier chat check failed",
			slog.String("code", string(outcome.Code)))
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if d.tests.fingerprint == fingerprint {
		now := e.now()
		d.health.chat = telegram.Observation{At: now, Outcome: outcome}
		if outcome.Code == telegram.OK {
			d.health.chatOK = now
		}
	}
}

func (e *Engine) NotifierStatus(now time.Time) (NotifierStatus, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.delivery == nil || !e.delivery.enabled {
		return NotifierStatus{}, false
	}
	return e.notifierStatus(now), true
}

func (e *Engine) notifierStatus(now time.Time) NotifierStatus {
	d := e.delivery
	h := d.health
	status := NotifierStatus{
		Delivery:    string((telegram.Health{LastSuccessfulSend: h.lastSuccess}).RealSend(now)),
		LastOutcome: string(h.last.Outcome.Code), LastSuccess: h.lastSuccess,
		Token: result.OK, Chat: h.chatResult(now),
	}
	if status.LastOutcome == "" {
		status.LastOutcome = result.Pending
	}
	switch {
	case d.bot.Health().TokenRejected:
		status.Token = string(telegram.HTTP401)
	case h.credentials == "":
		status.Token = result.Pending
	case h.credentials != telegram.OK:
		status.Token = string(h.credentials)
	}
	for _, part := range d.parts {
		status.OldestSeconds = max(status.OldestSeconds, now.Sub(part.CreatedAt).Seconds())
	}
	if h.outboxUnavailable {
		status.Outbox = outboxUnavailable
	}
	status.Healthy = !h.outboxUnavailable && status.Token == result.OK &&
		status.Chat == result.OK &&
		status.OldestSeconds <= maxUndelivered.Seconds() &&
		status.Delivery != string(telegram.Stale)
	return status
}

func (h *notifierHealth) chatResult(now time.Time) string {
	code := h.chat.Outcome.Code
	switch {
	case h.chatRejected:
		return string(telegram.ChatRejected)
	case h.chat.At.IsZero():
		return result.Pending
	case now.Sub(h.chat.At) > maxChatAge:
		return staleReason
	case transientChatFailure(code) && !h.chatOK.IsZero() && now.Sub(h.chatOK) <= maxChatOKAge:
		return result.OK
	default:
		return string(code)
	}
}

// transientChatFailure reports a failure that doesn't prove the token or chat is misconfigured.
func transientChatFailure(code telegram.Code) bool {
	switch code {
	case telegram.RateLimited, telegram.Timeout, telegram.Unavailable:
		return true
	case telegram.OK, telegram.InvalidFiles, telegram.InvalidFingerprintKey, telegram.HTTP401,
		telegram.ChatRejected, telegram.Rejected, telegram.NotMember, telegram.Restricted:
		return false
	default:
		return false
	}
}

func (e *Engine) observeNotifier(now time.Time) {
	if e.metrics == nil || !e.delivery.enabled {
		return
	}
	status := e.notifierStatus(now)
	e.metrics.Gauge("argus_notifier_healthy", nil).Set(gauge(status.Healthy))
	e.metrics.Gauge("argus_notifier_oldest_undelivered_seconds", nil).Set(status.OldestSeconds)
}

// Watchdog evaluates the public health contract. The caller supplies the probe
// scheduler heartbeat from the same process.
func (e *Engine) Watchdog(now, lastSchedulerTick time.Time) bool {
	if lastSchedulerTick.IsZero() || !within(now, lastSchedulerTick, e.started, probe.MaxTickAge) ||
		e.db == nil || !storeReady(e.db.Health()) {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.fresh(now) || !e.selfTestOK(now) {
		return false
	}
	return e.delivery == nil || !e.delivery.enabled || e.notifierStatus(now).Healthy
}

func storeReady(health store.Health) bool {
	return health.LastWrite == result.OK && health.Result() == result.OK
}
