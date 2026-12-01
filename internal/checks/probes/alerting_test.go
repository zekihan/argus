package probes

import (
	"context"
	"encoding/csv"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zekihan/argus/internal/alert"
	"github.com/zekihan/argus/internal/config"
	"github.com/zekihan/argus/internal/notify/telegram"
	"github.com/zekihan/argus/internal/probe"
	"github.com/zekihan/argus/internal/result"
	"github.com/zekihan/argus/internal/runner"
	"github.com/zekihan/argus/internal/store"
)

const lanProbe = "probes/ingress/lan-ipv6"

func TestProbeItemGatesAndShadowModeWhileAPIServerPages(t *testing.T) {
	cfg := loadGroups(t, config.Probes{}, config.Alerting{
		Mode: config.ModeOn, Modes: map[string]string{
			"*":                 config.ModeOff,
			"probes/*":          config.ModeShadow,
			config.InternetGate: config.ModeShadow,
		},
		GroupWaitSeconds: new(1),
		Policies: map[string]config.PolicyOverride{
			"fast": {
				DimensionOverride: config.DimensionOverride{
					AfterSeconds: new(0),
					MinFailures:  new(1),
				},
			},
			"ingress": {
				DimensionOverride: config.DimensionOverride{
					AfterSeconds: new(0),
					MinFailures:  new(1),
				},
			},
			"service": {
				DimensionOverride: config.DimensionOverride{
					AfterSeconds: new(0),
					MinFailures:  new(1),
				},
			},
		},
	}, []groupFixture{
		{Name: "paths", Items: []map[string]any{
			{"name": "gate", "kind": "tcp", "address": "192.168.1.2:443", "gate": "lan"},
			{
				"name":      "dependent",
				"kind":      "tcp",
				"address":   "192.168.1.3:443",
				"dependsOn": []string{"lan"},
			},
			{"name": "independent", "kind": "tcp", "address": "192.168.1.4:443"},
			{"name": "public", "kind": "tcp", "address": "external.example:443"},
		}},
	})
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		logger := slog.New(slog.DiscardHandler)
		r := runner.New(logger, "", nil, 0)
		policies := cfg.Alerting.ResolvedPolicies()
		g := Register(cfg.Probes, policies, r, nil)
		e, err := alert.New(ctx, alert.Options{
			Config: *cfg.Alerting, Logger: logger,
			Collections: append(g.Collections, alert.Collection{
				Route: config.APIServerGate, Gate: config.APIServerGate, BuiltIn: true,
				Unit: config.UnitCollection, Items: []string{""},
				Policy: policies["fast"], Interval: time.Minute, MaxAge: 3 * time.Minute,
			}),
		})
		if err != nil {
			t.Fatal(err)
		}
		bot := testBot{sent: make(chan telegram.Part, 8)}
		e.StartDelivery(ctx, bot, "test")
		r.SetSampleSink(e.Observe)
		start := time.Now()
		for _, id := range []string{
			config.InternetGate, "probes/paths/gate", "probes/paths/dependent",
			"probes/paths/independent", "probes/paths/public",
		} {
			g.Publish(ctx, probe.Sample{
				ItemID: id, StartedAt: start, EndedAt: start.Add(time.Second),
				Dimensions: map[string]string{connectDimension: "refused"},
			})
		}
		e.Observe(ctx, store.Batch{Samples: []store.Sample{{
			Collection: config.APIServerGate, StartedAt: start, EndedAt: start.Add(time.Second),
			Failures: map[string]string{"api": "forbidden"},
		}}})
		e.Tick(ctx, start.Add(2*time.Second))
		e.Tick(ctx, start.Add(3*time.Second))
		var delivery sync.WaitGroup
		delivery.Go(func() { e.RunDelivery(ctx) })
		defer func() { cancel(); delivery.Wait() }()
		assertAPIServerPage(t, bot.sent)
		synctest.Wait()
		select {
		case part := <-bot.sent:
			t.Fatalf("unexpected page: %s", part.Text)
		default:
		}
		assertProbeIncidents(t, e.IncidentViews(time.Now(), 20).Open)
	})
}

func assertAPIServerPage(t *testing.T, sent <-chan telegram.Part) {
	t.Helper()
	deadline := time.After(time.Second)
	for {
		select {
		case part := <-sent:
			if strings.Contains(part.Text, "probes/paths") ||
				strings.Contains(part.Text, config.InternetGate) {
				t.Fatalf("shadow scope sent a real page: %s", part.Text)
			}
			if strings.Contains(part.Text, config.APIServerGate) {
				return
			}
		case <-deadline:
			t.Fatal("no API server page")
		}
	}
}

func assertProbeIncidents(t *testing.T, incidents []alert.IncidentView) {
	t.Helper()
	byItem := make(map[string]alert.IncidentView, len(incidents))
	for _, i := range incidents {
		byItem[i.String()] = i
	}
	for key, expected := range map[string]string{
		"probes/paths/dependent": "lan", "probes/paths/public": config.InternetGate,
	} {
		i := byItem[key]
		if i.String() != key || i.Mode != config.ModeShadow ||
			i.Suppression.Gate != expected || !i.Fired.IsZero() {
			t.Fatalf("%s was not suppressed by %s: %+v", key, expected, i)
		}
	}
	for _, key := range []string{config.InternetGate, "probes/paths/independent"} {
		i := byItem[key]
		if i.Mode != config.ModeShadow || i.Shadow.At.IsZero() || !i.Real.At.IsZero() {
			t.Fatalf("%s did not fire only in shadow: %+v", key, i)
		}
	}
}

func TestIndependentLANPagingWithFrozenGatusInventory(t *testing.T) {
	cfg := loadGroups(t, config.Probes{}, config.Alerting{Mode: config.ModeOn}, scaleGroups(t))
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		logger := slog.New(slog.DiscardHandler)
		r := runner.New(logger, "", nil, 0)
		policies := cfg.Alerting.ResolvedPolicies()
		g := Register(cfg.Probes, policies, r, nil)
		var publicStarted, timedOut atomic.Int64
		public := fixtureWorkload(t, cfg.Probes, g.Items, &publicStarted, &timedOut)
		self := probe.SelfTest()
		self.Probe = scaleResult(result.OK)
		scheduler, err := probe.NewScheduler(
			append(g.Items, self),
			0,
			nil,
			func(ctx context.Context, sample probe.Sample) {
				if sample.ItemID != probe.SelfTestID {
					g.Publish(ctx, sample)
				}
			},
		)
		if err != nil {
			t.Fatal(err)
		}
		e, err := alert.New(ctx, alert.Options{
			Config:      *cfg.Alerting,
			Logger:      logger,
			Collections: g.Collections,
			QueueNow:    scheduler.QueueNow,
		})
		if err != nil {
			t.Fatal(err)
		}
		r.SetSampleSink(e.Observe)
		bot := testBot{sent: make(chan telegram.Part, 16)}
		e.StartDelivery(ctx, bot, "test")
		var worker sync.WaitGroup
		scheduler.QueueNow(public...)
		worker.Go(func() { e.Run(ctx) })
		worker.Go(func() { e.RunDelivery(ctx) })
		worker.Go(func() {
			if err := scheduler.Run(ctx); err != nil && ctx.Err() == nil {
				t.Error(err)
			}
		})
		defer func() { cancel(); worker.Wait() }()
		assertReservedSampling(t, scheduler, &publicStarted, len(public))
		budget := policies["ingress"].Failure.After + 2*probe.DefaultInterval + cfg.Alerting.GroupWait() + 10*time.Second
		awaitLANPage(t, bot.sent, start.Add(budget))
		if count := timedOut.Load(); count < 72 {
			t.Fatalf("only %d public attempts timed out by delivery", count)
		}
		t.Logf(
			"%s paged in %s under public timeouts (budget %s)",
			lanProbe,
			time.Since(start),
			budget,
		)
	})
}

func assertReservedSampling(
	t *testing.T,
	scheduler *probe.Scheduler,
	publicStarted *atomic.Int64,
	queued int,
) {
	t.Helper()
	synctest.Wait()
	if started := publicStarted.Load(); started != probe.DefaultMaxConcurrent ||
		started >= int64(queued) {
		t.Fatalf("ordinary pool has %d starts for %d queued probes", started, queued)
	}
	ids := []string{
		"probes/ingress/gatehouse",
		"probes/ingress/lan",
		"probes/dns/cluster-dns",
		probe.SelfTestID,
	}
	requested := time.Now()
	scheduler.QueueNow(ids...)
	<-time.After(time.Second)
	synctest.Wait()
	health := scheduler.Health()
	for _, id := range ids {
		completed := health.Items[id].LastCompleted
		if completed.Before(requested) || completed.Sub(requested) > time.Second {
			t.Errorf("%s missed its one-second sampling window with a full ordinary queue", id)
		}
	}
	if started := publicStarted.Load(); started != probe.DefaultMaxConcurrent {
		t.Fatalf("ordinary queue did not stay saturated: %d public probes started", started)
	}
}

func awaitLANPage(t *testing.T, sent <-chan telegram.Part, deadline time.Time) {
	t.Helper()
	timeout := time.After(time.Until(deadline))
	for {
		select {
		case part := <-sent:
			if strings.Contains(part.Text, lanProbe) {
				return
			}
		case <-timeout:
			t.Fatalf("%s missed its delivery deadline", lanProbe)
		}
	}
}

func scaleGroups(t *testing.T) []groupFixture {
	t.Helper()
	f, err := os.Open("testdata/gatus-inventory.csv")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	reader := csv.NewReader(f)
	reader.Comment = '#'
	reader.FieldsPerRecord = 4
	records, err := reader.ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	groups := map[string][]map[string]any{}
	for _, row := range records {
		group, name, path, policy := row[0], row[1], row[2], row[3]
		address := "192.168.1.2:443"
		if path == "public" {
			address = "timed-out.example:443"
		}
		fields := map[string]any{"name": name, "kind": "tcp", "address": address, "alert": policy}
		switch group + "/" + name {
		case "ingress/gatehouse", "dns/cluster-dns":
			fields["gate"] = name
		case "ingress/lan":
			fields["gate"], fields["dependsOn"] = name, []string{"gatehouse", "cluster-dns"}
		case "ingress/lan-ipv6":
			fields["address"], fields["dependsOn"] = "[fd00::81]:443", []string{"lan"}
		}
		groups[group] = append(groups[group], fields)
	}
	out := make([]groupFixture, 0, len(groups))
	for name, items := range groups {
		out = append(out, groupFixture{name, items})
	}
	return out
}

func fixtureWorkload(
	t *testing.T,
	cfg *config.Probes,
	items []probe.Item,
	publicStarted, timedOut *atomic.Int64,
) []string {
	t.Helper()
	public := make(map[string]bool)
	for _, group := range cfg.Groups() {
		for _, item := range group.Items {
			public[group.Route()+"/"+item.Name] = slices.Contains(
				item.DependsOn,
				config.InternetGate,
			)
		}
	}
	if len(items) != 111 {
		t.Fatalf("expected 110 generated probes and the internet gate, got %d", len(items))
	}
	var publicIDs []string
	for i, item := range items {
		switch {
		case item.ID == lanProbe:
			items[i].Probe = scaleResult("refused")
		case public[item.ID]:
			publicIDs = append(publicIDs, item.ID)
			items[i].Probe = func(ctx context.Context, _ probe.Attempt) map[string]string {
				publicStarted.Add(1)
				<-ctx.Done()
				timedOut.Add(1)
				return map[string]string{connectDimension: "timeout"}
			}
		case item.ID == config.InternetGate:
			items[i].Probe = func(ctx context.Context, _ probe.Attempt) map[string]string {
				<-ctx.Done()
				return map[string]string{connectDimension: "timeout"}
			}
		default:
			items[i].Probe = scaleResult(result.OK)
		}
	}
	return publicIDs
}

func scaleResult(code string) probe.Probe {
	return func(context.Context, probe.Attempt) map[string]string {
		return map[string]string{connectDimension: code}
	}
}
