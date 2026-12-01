package alert

import (
	"crypto/rand"
	"encoding/hex"
	"strconv"
	"time"

	"github.com/zekihan/argus/internal/config"
	"github.com/zekihan/argus/internal/notify/telegram"
	"github.com/zekihan/argus/internal/store"
)

const (
	kindSetup          = "setup"
	kindWeekly         = "weekly"
	fingerprintKeySize = 32
)

type testMessages struct {
	key         []byte
	fingerprint string
	lastSetup   string
	keyWritten  bool
	lastWeekly  time.Time
}

func (t *testMessages) restore(meta map[string]string) {
	key, err := hex.DecodeString(meta[store.TelegramKey])
	if err == nil && len(key) == fingerprintKeySize {
		t.key, t.keyWritten = key, true
		t.lastSetup = meta[store.TelegramHash]
	} else {
		t.key = make([]byte, fingerprintKeySize)
		rand.Read(t.key)
	}
	t.lastWeekly = metaTime(meta[store.WeeklyMessage])
}

func (e *Engine) checkCredentials() {
	d := e.delivery
	fingerprint, code := d.bot.Fingerprint(d.tests.key)
	e.mu.Lock()
	defer e.mu.Unlock()

	d.health.credentials = code
	if code == telegram.OK && d.tests.fingerprint != fingerprint {
		d.tests.fingerprint = fingerprint
		d.nextTry, d.attempts = time.Time{}, 0
		d.health.chat, d.health.chatOK = telegram.Observation{}, time.Time{}
		d.health.chatRejected = false
		select {
		case d.chatWake <- struct{}{}:
		default:
		}
	}
}

func (e *Engine) stageTestMessages(now time.Time) {
	d := e.delivery
	t := &d.tests
	if t.fingerprint != "" && t.fingerprint != t.lastSetup {
		if !t.keyWritten {
			e.modeWrites[store.TelegramKey] = hex.EncodeToString(t.key)
			t.keyWritten = true
		}
		t.lastSetup = t.fingerprint
		e.modeWrites[store.TelegramHash] = t.fingerprint
		e.testNotice(kindSetup, "Argus notifier configured", now)
	}
	latest := latestWeekly(now, e.cfg.WeeklyTest)
	if t.lastWeekly.Before(latest) {
		t.lastWeekly = latest
		e.modeWrites[store.WeeklyMessage] = latest.Format(time.RFC3339Nano)
		count := 0
		for _, i := range e.incidents {
			if i.State != closed {
				count++
			}
		}
		e.testNotice(kindWeekly, "Argus "+d.version+" weekly test, "+
			strconv.Itoa(count)+" open incidents", now)
	}
}

func latestWeekly(now time.Time, schedule config.WeeklyTest) time.Time {
	day, ok := config.Weekday(schedule.Weekday)
	if !ok {
		day = time.Monday
	}
	minute, ok := config.MinuteOfDay(schedule.Time)
	if !ok {
		minute = 6 * 60
	}
	utc := now.UTC()
	offset := (int(utc.Weekday()) - int(day) + 7) % 7
	at := time.Date(utc.Year(), utc.Month(), utc.Day()-offset, 0, minute, 0, 0, time.UTC)
	if at.After(now) {
		at = at.AddDate(0, 0, -7)
	}
	return at
}

func (e *Engine) testNotice(kind, text string, now time.Time) {
	if e.cfg.Source != "" {
		text += " · " + e.cfg.Source
	}
	e.putLines(e.withStatus([]telegram.Line{{Text: text}}), nil, kind, true, now)
}

func metaTime(value string) time.Time {
	at, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return time.Time{}
	}
	return at
}
