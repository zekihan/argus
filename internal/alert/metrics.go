package alert

import (
	"io"
	"strconv"
	"time"

	"github.com/zekihan/go-commons/metrics"

	"github.com/zekihan/argus/internal/result"
	"github.com/zekihan/argus/internal/store"
)

const itemLabel = "item"

func (e *Engine) observeSample(sample store.Sample) {
	if e.metrics == nil {
		return
	}
	e.metrics.Counter("argus_item_samples_total", metrics.Labels{
		collectionDimension: sample.Collection, itemLabel: sample.Item,
		"healthy": strconv.FormatBool(sample.Healthy),
	}).Inc()
}

type itemHealth struct {
	route, name    string
	healthy, fresh bool
	dimensions     map[string]string
}

func (e *Engine) itemHealthSnapshot() []itemHealth {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.now()
	var items []itemHealth
	for _, c := range e.collections {
		if !c.enabled() && c.ItemSettings == nil {
			continue
		}
		for name, state := range c.items {
			if state.last.IsZero() || (name == "" && c.hasSummary) {
				continue
			}
			age := now.Sub(state.last)
			items = append(items, itemHealth{
				route: c.Route, name: name,
				healthy: state.healthy, dimensions: state.dimensions,
				fresh: age >= -time.Minute && age <= c.forItem(name).MaxAge,
			})
		}
	}
	return items
}

// WriteItemMetrics exports only the current inventory. Counters stay in the
// long-lived registry, while retired items and dimensions leave the gauges.
func (e *Engine) WriteItemMetrics(w io.Writer) {
	if e.metrics == nil {
		return
	}
	snapshot := metrics.New()
	for _, item := range e.itemHealthSnapshot() {
		labels := metrics.Labels{collectionDimension: item.route, itemLabel: item.name}
		snapshot.Gauge("argus_item_healthy", labels).Set(gauge(item.fresh && item.healthy))
		for dimension, code := range item.dimensions {
			snapshot.Gauge("argus_dimension_healthy", metrics.Labels{
				collectionDimension: item.route, itemLabel: item.name, "dimension": dimension,
			}).Set(gauge(item.fresh && result.Healthy(code)))
		}
	}
	snapshot.WritePrometheus(w)
}

func (e *Engine) observeIncident(i *Incident) {
	if e.metrics == nil {
		return
	}
	for _, state := range []string{pending, firing, resolving, closed} {
		e.metrics.Gauge("argus_incident_state", metrics.Labels{
			collectionDimension: i.Collection, itemLabel: i.Item, "state": state,
		}).Set(gauge(i.State == state))
	}
}

// SelfTestHealthy computes the metric even when the evaluator stops ticking.
func (e *Engine) SelfTestHealthy() bool {
	return e.SelfTestOK(e.now())
}

func (e *Engine) evaluateSelfTest(now time.Time) {
	if i := e.selfTestClosed; i != nil {
		if m, ok := i.notification(i.Real, now); ok && m.kind == kindResolved {
			e.testResolved = now
		}
		e.selfTestClosed = nil
	}
	i := e.collections[SelfTestCollection].subject(SelfTestItem).current
	if i != nil {
		e.updateSuppression(i, now)
		if m, ok := i.notification(i.Real, now); ok && m.kind == kindFiring {
			i.Real, e.testFired = m.next, now
		}
	}
}

func gauge(value bool) float64 {
	if value {
		return 1
	}
	return 0
}
