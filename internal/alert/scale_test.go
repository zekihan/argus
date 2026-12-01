package alert

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zekihan/argus/internal/config"
	"github.com/zekihan/argus/internal/notify/telegram"
	"github.com/zekihan/argus/internal/probe"
	"github.com/zekihan/argus/internal/result"
	"github.com/zekihan/argus/internal/store"
)

const (
	loadGate   = "lan-gate"
	loadLAN    = "probes/lan"
	loadPath   = loadLAN + "/route"
	loadPublic = "probes/public"
)

type loadNotifier struct {
	paged chan time.Time
}

func (b *loadNotifier) Send(_ context.Context, part telegram.Part, _ bool) telegram.Outcome {
	if strings.Contains(part.Text, loadPath) {
		select {
		case b.paged <- time.Now():
		default:
		}
	}
	return telegram.Outcome{Code: telegram.OK}
}

func (*loadNotifier) CheckChat(context.Context) telegram.Outcome {
	return telegram.Outcome{Code: telegram.OK}
}

func (*loadNotifier) Fingerprint([]byte) (string, telegram.Code) {
	return "", telegram.InvalidFiles
}

func (*loadNotifier) Health() telegram.Health { return telegram.Health{} }

func TestIndependentPagingWith110ScheduledItems(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		start := time.Now()
		specs, probes := loadInventory()
		bot := &loadNotifier{paged: make(chan time.Time, 1)}
		e, scheduler := loadRuntime(ctx, t, specs, probes, bot)
		var wg sync.WaitGroup
		wg.Go(func() { e.Run(ctx) })
		wg.Go(func() { e.RunDelivery(ctx) })
		wg.Go(func() {
			if err := scheduler.Run(ctx); err != nil && ctx.Err() == nil {
				t.Error(err)
			}
		})
		budget := 3*time.Minute + 2*probe.DefaultInterval + 30*time.Second + evaluationInterval
		select {
		case paged := <-bot.paged:
			t.Logf(
				"independent LAN page delivered in %s with 108 public timeouts",
				paged.Sub(start),
			)
		case <-time.After(budget):
			t.Errorf("independent LAN page missed %s budget with full public timeouts", budget)
		}
		cancel()
		wg.Wait()
	})
}

func loadRuntime(
	ctx context.Context, t *testing.T, specs []Collection, probes []probe.Item, bot *loadNotifier,
) (*Engine, *probe.Scheduler) {
	t.Helper()
	var scheduler *probe.Scheduler
	e, err := New(ctx, Options{
		Config: config.Alerting{Mode: config.ModeOn}, Collections: specs,
		Logger:   slog.New(slog.DiscardHandler),
		QueueNow: func(items ...string) { scheduler.QueueNow(items...) },
	})
	if err != nil {
		t.Fatal(err)
	}
	scheduler, err = probe.NewScheduler(
		probes,
		0,
		nil,
		func(ctx context.Context, observation probe.Sample) {
			route, item := observation.ItemID, ""
			if split := strings.LastIndexByte(route, '/'); split >= 0 {
				route, item = route[:split], route[split+1:]
			}
			e.Observe(ctx, store.Batch{Samples: []store.Sample{
				{
					Collection: route,
					Item:       item,
					StartedAt:  observation.StartedAt,
					EndedAt:    observation.EndedAt,
					Healthy:    observation.Healthy,
					Failures:   observation.Failures,
				},
			}})
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	e.StartDelivery(ctx, bot, deliveryVersion)
	return e, scheduler
}

func loadInventory() ([]Collection, []probe.Item) {
	public := collection(loadPublic, 5*time.Minute, time.Minute, 2)
	public.Unit = config.UnitItem
	lan := collection(loadLAN, 3*time.Minute, time.Minute, 2)
	lan.Unit, lan.Producer, lan.DependsOn = config.UnitItem, loadPath, []string{loadGate}
	gate := collection(loadGate, 3*time.Minute, time.Minute, 2)
	gate.Gate = loadGate
	probes := make([]probe.Item, 0, 110)
	probes = append(
		probes,
		probe.Item{
			ID:   loadGate,
			Gate: true,
			Probe: func(context.Context, probe.Attempt) map[string]string {
				return map[string]string{testDim: result.OK}
			},
		},
		probe.Item{ID: loadPath, Probe: func(context.Context, probe.Attempt) map[string]string {
			return map[string]string{testDim: testFail}
		}},
	)
	for item := range 108 {
		probes = append(probes, probe.Item{
			ID: fmt.Sprintf("%s/item-%03d", loadPublic, item),
			Probe: func(ctx context.Context, _ probe.Attempt) map[string]string {
				<-ctx.Done()
				return map[string]string{testDim: "timeout"}
			},
		})
	}
	return []Collection{gate, lan, public}, probes
}
