// Package probes wires scheduled probe groups into the collection adapters.
package probes

import (
	"context"
	"net"
	"strings"
	"time"

	"github.com/zekihan/go-commons/metrics"

	"github.com/zekihan/argus/internal/alert"
	"github.com/zekihan/argus/internal/config"
	"github.com/zekihan/argus/internal/probe"
	"github.com/zekihan/argus/internal/result"
	"github.com/zekihan/argus/internal/runner"
)

const connectDimension = "connect"

type target struct {
	route, name, domain string
}

type Groups struct {
	Items       []probe.Item
	Collections []alert.Collection
	targets     map[string]target
	runner      *runner.Runner
	metrics     *metrics.Registry
}

// Register attaches the probe routes and builds the matching scheduler and alert inventory.
func Register(
	cfg *config.Probes,
	policies map[string]config.Policy,
	r *runner.Runner,
	reg *metrics.Registry,
) *Groups {
	g := &Groups{targets: make(map[string]target), runner: r, metrics: reg}
	for _, group := range cfg.Groups() {
		g.registerGroup(group, policies)
	}
	if len(g.Items) != 0 {
		g.registerInternet(cfg.Resolvers.Internet, policies["ingress"])
	}
	return g
}

// Publish routes a completed probe sample to the API, incident engine and store.
func (g *Groups) Publish(ctx context.Context, sample probe.Sample) {
	t := g.targets[sample.ItemID]
	item := result.Item{
		Target: t.name, Results: sample.Dimensions, Latency: &sample.Latency,
		Values:  map[string]any{"durationSeconds": sample.Latency.Seconds()},
		Timings: sample.Details.Timings,
	}
	if item.Timings != (result.PhaseTimings{}) {
		item.Values["timings"] = item.Timings
	}
	if !sample.Details.CertificateNotAfter.IsZero() {
		item.Values["certificateNotAfter"] = sample.Details.CertificateNotAfter.UTC()
	}
	if !sample.Details.DomainExpiry.IsZero() {
		item.Values["domainExpiry"] = sample.Details.DomainExpiry.UTC()
	}
	if sample.Details.DNSAnswers != nil {
		item.Values["answers"] = sample.Details.DNSAnswers
	}
	g.observe(t, sample)
	g.runner.PublishScheduled(ctx, t.route, item, sample.StartedAt, sample.EndedAt)
}

func (g *Groups) registerGroup(group config.ProbeGroup, policies map[string]config.Policy) {
	spec := alert.Collection{
		Route: group.Route(), Scope: config.ProbeScope, Unit: config.UnitItem,
		ItemSettings: make(map[string]alert.ItemSettings, len(group.Items)),
	}
	inventory := make([]runner.ScheduledItem, 0, len(group.Items))
	for _, settings := range group.Items {
		item := settings.Schedule(group.Route() + "/" + settings.Name)
		g.Items = append(g.Items, item)
		g.targets[item.ID] = target{
			spec.Route,
			settings.Name,
			strings.ToLower(strings.TrimSuffix(settings.Domain, ".")),
		}
		spec.Items = append(spec.Items, settings.Name)
		spec.ItemSettings[settings.Name] = alert.ItemSettings{
			Producer: item.ID, Gate: settings.Gate, DependsOn: settings.DependsOn,
			Policy: policies[settings.Alert], Interval: item.Interval, MaxAge: item.MaxSampleAge,
		}
		inventory = append(
			inventory,
			runner.ScheduledItem{Name: settings.Name, MaxAge: item.MaxSampleAge},
		)
	}
	g.Collections = append(g.Collections, spec)
	g.runner.AddScheduled(spec.Route, inventory)
}

func (g *Groups) registerInternet(servers []string, policy config.Policy) {
	item := probe.Item{
		ID: config.InternetGate, Gate: true, Interval: time.Minute,
		Timeout: probe.DefaultTimeout, MaxSampleAge: 3 * time.Minute,
		Probe: internetProbe(servers, &net.Dialer{}),
	}
	g.Items = append(g.Items, item)
	g.targets[item.ID] = target{route: config.InternetGate}
	g.Collections = append(g.Collections, alert.Collection{
		Route: item.ID, Producer: item.ID, Gate: item.ID, BuiltIn: true,
		Unit: config.UnitCollection, Items: []string{""}, Policy: policy,
		Interval: item.Interval, MaxAge: item.MaxSampleAge,
	})
	g.runner.AddScheduled(item.ID, []runner.ScheduledItem{{MaxAge: item.MaxSampleAge}})
}

func internetProbe(servers []string, dialer probe.Dialer) probe.Probe {
	addresses := make([]string, 0, len(servers))
	for _, server := range servers {
		if _, _, err := net.SplitHostPort(server); err != nil {
			server = net.JoinHostPort(server, "53")
		}
		addresses = append(addresses, server)
	}
	return func(ctx context.Context, _ probe.Attempt) map[string]string {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		answers := make(chan bool, len(addresses))
		for _, address := range addresses {
			go func() {
				conn, err := dialer.DialContext(ctx, "tcp", address)
				if err == nil {
					_ = conn.Close()
				}
				answers <- err == nil
			}()
		}
		for range addresses {
			select {
			case success := <-answers:
				if success {
					return map[string]string{connectDimension: result.OK}
				}
			case <-ctx.Done():
				return map[string]string{connectDimension: "timeout"}
			}
		}
		if ctx.Err() != nil {
			return map[string]string{connectDimension: "timeout"}
		}
		return map[string]string{connectDimension: "connect_failed"}
	}
}

func (g *Groups) observe(t target, sample probe.Sample) {
	if g.metrics == nil {
		return
	}
	labels := metrics.Labels{"collection": t.route, "item": t.name}
	g.metrics.Gauge("argus_probe_duration_seconds", labels).Set(sample.Latency.Seconds())
	if expiry := sample.Details.CertificateNotAfter; !expiry.IsZero() {
		g.metrics.Gauge("argus_certificate_not_after_timestamp_seconds", labels).
			Set(float64(expiry.Unix()))
	}
	if expiry := sample.Details.DomainExpiry; !expiry.IsZero() {
		g.metrics.Gauge("argus_domain_expiry_timestamp_seconds", metrics.Labels{"domain": t.domain}).
			Set(float64(expiry.Unix()))
	}
}
