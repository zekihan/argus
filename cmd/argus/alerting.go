package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/zekihan/go-commons/metrics"

	"github.com/zekihan/argus/internal/alert"
	"github.com/zekihan/argus/internal/checks/probes"
	"github.com/zekihan/argus/internal/config"
	"github.com/zekihan/argus/internal/notify/telegram"
	"github.com/zekihan/argus/internal/probe"
	"github.com/zekihan/argus/internal/result"
	"github.com/zekihan/argus/internal/runner"
	"github.com/zekihan/argus/internal/store"
)

type alertRuntime struct {
	engine    *alert.Engine
	scheduler *probe.Scheduler
}

func buildAlerting(
	ctx context.Context, cfg config.Config, r *runner.Runner, db *store.Store,
	hasAPI bool, logger *slog.Logger, reg *metrics.Registry,
) (*alertRuntime, error) {
	var alerts config.Alerting
	if cfg.Alerting != nil {
		alerts = *cfg.Alerting
	}
	collections, err := alertCollections(cfg, r, alerts, hasAPI)
	if err != nil {
		return nil, err
	}
	groups := probes.Register(cfg.Probes, alerts.ResolvedPolicies(), r, reg)
	collections = append(collections, groups.Collections...)
	var e *alert.Engine
	items := append(groups.Items, probe.SelfTest())
	maxConcurrent := 0
	if cfg.Probes != nil {
		maxConcurrent = cfg.Probes.MaxConcurrentProbes
	}
	scheduler, err := probe.NewScheduler(items, maxConcurrent, nil,
		func(ctx context.Context, sample probe.Sample) {
			if sample.ItemID == probe.SelfTestID {
				e.Observe(ctx, selfTestBatch(sample))
				return
			}
			groups.Publish(ctx, sample)
		})
	if err != nil {
		return nil, errors.New("probe: scheduler_failed")
	}
	e, err = alert.New(ctx, alert.Options{
		Config: alerts, Collections: collections, Store: db, Logger: logger, Metrics: reg,
		QueueNow: func(ids ...string) {
			r.QueueNow(ids...)
			scheduler.QueueNow(ids...)
		},
	})
	if err != nil {
		return nil, err
	}
	var credentials config.Telegram
	if alerts.Telegram != nil {
		credentials = *alerts.Telegram
	}
	bot := telegram.New(credentials.BotTokenFile, credentials.ChatIDFile)
	e.StartDelivery(ctx, bot, version)
	r.SetSampleSink(e.Observe)
	runtime := &alertRuntime{engine: e, scheduler: scheduler}
	if cfg.Alerting != nil {
		r.SetAlertStatus(runtime.status)
	}
	return runtime, nil
}

func alertCollections(
	cfg config.Config, r *runner.Runner, alerts config.Alerting, hasAPI bool,
) ([]alert.Collection, error) {
	policies := alerts.ResolvedPolicies()
	enabled := make(map[string]config.AlertSettings)
	for _, check := range cfg.Enabled() {
		enabled[check.Name] = check.Alerts()
	}
	var collections []alert.Collection
	for _, entry := range r.Catalog() {
		settings, ok := enabled[entry.Check]
		if !ok {
			return nil, errors.New("alerting: missing settings for registered check")
		}
		for _, c := range entry.Collections {
			spec := alert.Collection{
				Route:     c.Route,
				Scope:     entry.Check,
				Producer:  entry.Check,
				Gate:      settings.Gate,
				DependsOn: settings.DependsOn,
				Unit:      settings.AlertUnit,
				Interval:  entry.Timing.Interval,
				MaxAge:    entry.Timing.MaxAge,
				Policy:    policies[settings.Alert],
			}
			if c.Singleton {
				spec.Items = []string{""}
			}
			for _, item := range c.Items {
				spec.Items = append(spec.Items, item.Target)
			}
			collections = append(collections, spec)
		}
	}
	if hasAPI {
		collections = append(collections, alert.Collection{
			Route:    config.APIServerGate,
			Producer: config.APIServerGate,
			Gate:     config.APIServerGate,
			BuiltIn:  true,
			Unit:     config.UnitCollection,
			Items:    []string{""},
			Policy:   policies["fast"],
			Interval: time.Duration(cfg.PollIntervalSeconds) * time.Second,
			MaxAge:   time.Duration(cfg.MaxSampleAgeSeconds) * time.Second,
		})
	}
	return collections, nil
}

func selfTestBatch(sample probe.Sample) store.Batch {
	return store.Batch{Producer: probe.SelfTestID, Samples: []store.Sample{{
		Collection: alert.SelfTestCollection, Item: alert.SelfTestItem,
		StartedAt: sample.StartedAt, EndedAt: sample.EndedAt,
		Healthy: sample.Healthy, Failures: sample.Failures, Dimensions: sample.Dimensions,
	}}}
}

func (a *alertRuntime) Watchdog(now time.Time) bool {
	return a.engine.Watchdog(now, a.scheduler.Health().LastTick)
}

func (a *alertRuntime) run(ctx context.Context, runChecks func(context.Context)) {
	var wg sync.WaitGroup
	wg.Go(func() { a.engine.Run(ctx) })
	wg.Go(func() { a.engine.RunDelivery(ctx) })
	wg.Go(func() { a.engine.RunChatChecks(ctx) })
	wg.Go(func() {
		if err := a.scheduler.Run(ctx); err != nil && ctx.Err() == nil {
			a.engine.SchedulerFailed(ctx)
		}
	})
	runChecks(ctx)
	wg.Wait()
	a.engine.Flush(ctx)
}

func requiresAlertAPI(cfg config.Config) bool {
	if cfg.Alerting == nil {
		return false
	}
	for _, group := range cfg.Probes.Groups() {
		if cfg.Alerting.EffectiveMode(group.Route(), config.ProbeScope) != config.ModeOff &&
			slices.ContainsFunc(group.Items, func(item config.ProbeItem) bool {
				return slices.Contains(item.DependsOn, config.APIServerGate)
			}) {
			return true
		}
	}
	return slices.ContainsFunc(cfg.Enabled(), func(check config.EnabledCheck) bool {
		return slices.Contains(check.DependsOn, config.APIServerGate) &&
			slices.ContainsFunc(check.AlertRoutes(), func(route string) bool {
				return cfg.Alerting.EffectiveMode(route, check.Name) != config.ModeOff
			})
	})
}

func (a *alertRuntime) metricsHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r)
		if r.URL.Path == "/metrics" {
			a.engine.WriteItemMetrics(w)
			ok := 0
			if a.engine.SelfTestHealthy() {
				ok = 1
			}
			_, _ = fmt.Fprintf(w, "argus_selftest_ok %d\n", ok)
		}
	})
}

func (a *alertRuntime) status(
	now time.Time,
	results map[string]string,
	values map[string]any,
) []string {
	values["alertingModes"] = a.engine.Modes()
	status, enabled := a.engine.NotifierStatus(now)
	if !enabled {
		return nil
	}
	const notifier, notifierChat = "notifier", "notifier_chat"
	values[notifier] = status
	results[notifierChat] = status.Chat
	results[notifier] = result.OK
	if !status.Healthy {
		results[notifier] = status.Reason()
	}
	return []string{notifier, notifierChat}
}
