package runner

import (
	"context"
	"encoding/json"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/zekihan/argus/internal/config"
	"github.com/zekihan/argus/internal/result"
	"github.com/zekihan/argus/internal/store"
)

const (
	storeTimeout    = 5 * time.Second
	storeAttempts   = 3
	storeBackoff    = 500 * time.Millisecond
	retireRetry     = 10 * time.Second
	collectionOwner = "runner"
)

func (r *Runner) SetStore(db *store.Store) { r.store = db }

// LedgerSnapshot serves the operator ledger route when persistence is configured.
func (r *Runner) LedgerSnapshot(ctx context.Context) (json.RawMessage, bool, error) {
	if r.store == nil {
		return nil, false, nil
	}
	document, err := r.store.LedgerSnapshot(ctx)
	return document, true, err
}

func (r *Runner) record(
	ctx context.Context, e *entry, previous, current []result.Collection,
	start, end time.Time, status string, timers *store.Timers,
) {
	if (r.store == nil && r.sampleSink == nil) || ctx.Err() != nil {
		return
	}
	batch := store.Batch{
		Producer:  e.check.Name(),
		Owner:     collectionOwner,
		Inventory: map[string][]string{},
		Timers:    timers,
	}
	attempt := store.Sample{StartedAt: start, EndedAt: end, ValidFor: e.timing.MaxAge}
	for _, described := range e.described {
		c, found := findCollection(current, described.Route)
		collectionStatus := status
		if !found {
			c, _ = findCollection(previous, described.Route)
			if status == result.OK {
				collectionStatus = "missing"
			}
		}
		appendSamples(&batch, attempt, described, c, collectionStatus)
		if r.sampleSink != nil && !described.Singleton {
			appendSummary(&batch, attempt, described.Route, c, collectionStatus)
		}
	}
	if r.sampleSink != nil {
		r.sampleSink(ctx, batch)
	}
	if r.store != nil {
		r.persistSamples(ctx, batch)
	}
}

// persistSamples retries, because the timeout includes the wait behind other
// writers. After a restart every check writes at once, and a batch dropped then
// kept the store unhealthy until that check ran again, up to 15 minutes later.
func (r *Runner) persistSamples(ctx context.Context, batch store.Batch) {
	for attempt := range storeAttempts {
		if attempt > 0 {
			select {
			case <-ctx.Done():
			case <-time.After(storeBackoff):
			}
		}
		if err := r.recordSamples(ctx, batch); err == nil || ctx.Err() != nil {
			return
		}
	}
	r.logger.ErrorContext(ctx, "Store write failed",
		slog.String("check", batch.Producer),
		slog.String("code", store.Unpersisted),
	)
}

func (r *Runner) recordSamples(ctx context.Context, batch store.Batch) error {
	writeCtx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	return r.store.Record(writeCtx, batch)
}

func appendSamples(
	batch *store.Batch, sample store.Sample, described, collected result.Collection, status string,
) {
	sample.Collection = described.Route
	if described.Singleton {
		setSampleResults(&sample, collected.Results, status, nil)
		batch.Samples = append(batch.Samples, sample)
		return
	}

	items := make(map[string]result.Item, len(collected.Items)+len(described.Items))
	for _, item := range described.Items {
		items[item.Target] = item
	}
	for _, item := range collected.Items {
		items[item.Target] = item
	}
	var inventory []string
	for name, item := range items {
		itemStatus := status
		if status == result.OK && item.Results == nil {
			itemStatus = "missing"
		}
		sample.Item = name
		item = item.Refined(sample.EndedAt)
		setSampleResults(&sample, item.Results, itemStatus, item.DetailDimensions)
		sample.Latency = nil
		if itemStatus == result.OK {
			sample.Latency = item.Latency
		}
		batch.Samples = append(batch.Samples, sample)
		inventory = append(inventory, name)
	}
	if status == result.OK {
		batch.Inventory[described.Route] = inventory
	}
}

func appendSummary(
	batch *store.Batch, sample store.Sample, route string, c result.Collection, status string,
) {
	sample.Collection = route
	setSampleResults(&sample, c.Results, status, nil)
	batch.Summaries = append(batch.Summaries, sample)
}

func setSampleResults(
	sample *store.Sample, results map[string]string, status string, detailDimensions []string,
) {
	sample.Failures = failures(results, status, detailDimensions)
	sample.Healthy = len(sample.Failures) == 0
	sample.Dimensions = map[string]string{"collection": status}
	if status == result.OK {
		for dimension, value := range results {
			if result.Healthy(value) {
				sample.Dimensions[dimension] = value
			}
		}
	}
	maps.Copy(sample.Dimensions, sample.Failures)
}

func failures(
	results map[string]string,
	status string,
	detailDimensions []string,
) map[string]string {
	if status != result.OK {
		return map[string]string{"collection": result.ReasonCode(status)}
	}
	var out map[string]string
	for name, value := range results {
		if !result.Healthy(value) {
			if out == nil {
				out = map[string]string{}
			}
			code := result.ReasonCode(value)
			if slices.Contains(detailDimensions, name) && value != "unavailable" &&
				value != "unknown" {
				code = "probe_failed"
			}
			out[name] = code
		}
	}
	return out
}

// retireCollections retries until the store accepts the inventory, so a
// startup write failure doesn't leave the store reporting unpersisted.
func (r *Runner) retireCollections(ctx context.Context) {
	if r.store == nil {
		return
	}
	var routes []string
	if r.prober != nil {
		routes = append(routes, config.APIServerGate)
	}
	for _, e := range r.entries {
		for _, collection := range e.described {
			routes = append(routes, collection.Route)
		}
	}
	for route := range r.scheduled {
		routes = append(routes, route)
	}
	delay := retireRetry
	for {
		writeCtx, cancel := context.WithTimeout(ctx, storeTimeout)
		err := r.store.RetireCollections(writeCtx, collectionOwner, routes)
		cancel()
		if err == nil || ctx.Err() != nil {
			return
		}
		r.logger.ErrorContext(
			ctx,
			"Store inventory update failed",
			slog.String("code", store.Unpersisted),
		)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		delay = min(delay*2, 5*time.Minute)
	}
}
