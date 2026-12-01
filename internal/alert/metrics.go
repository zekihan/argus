package alert

import (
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
	labels := metrics.Labels{collectionDimension: sample.Collection, itemLabel: sample.Item}
	e.metrics.Gauge("argus_item_healthy", labels).Set(gauge(sample.Healthy))
	e.metrics.Counter("argus_item_samples_total", metrics.Labels{
		collectionDimension: sample.Collection, itemLabel: sample.Item,
		"healthy": strconv.FormatBool(sample.Healthy),
	}).Inc()
	for dimension, code := range sample.Dimensions {
		e.metrics.Gauge("argus_dimension_healthy", metrics.Labels{
			collectionDimension: sample.Collection, itemLabel: sample.Item, "dimension": dimension,
		}).Set(gauge(result.Healthy(code)))
	}
}

func (e *Engine) observeStale(c *collectionState, item string, state *sampleState) {
	if e.metrics == nil {
		return
	}
	e.metrics.Gauge("argus_item_healthy", metrics.Labels{collectionDimension: c.Route, itemLabel: item}).
		Set(0)
	for dimension := range state.dimensions {
		e.metrics.Gauge("argus_dimension_healthy", metrics.Labels{
			collectionDimension: c.Route, itemLabel: item, "dimension": dimension,
		}).Set(0)
	}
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
