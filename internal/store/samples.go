package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/zekihan/argus/internal/result"
)

// Sample is one completed attempt for a collection item or a probe.
type Sample struct {
	Collection string
	Item       string
	StartedAt  time.Time
	EndedAt    time.Time
	Healthy    bool
	Failures   map[string]string
	// Dimensions carries completed result codes for the alert evaluator and metrics.
	Dimensions map[string]string
	Latency    *time.Duration
	Timings    result.PhaseTimings
	// ValidFor bounds the time credited to this verdict before the next sample.
	ValidFor time.Duration
	// EveryAttempt retains identical samples as well as changes, for probes.
	EveryAttempt bool
}

type Batch struct {
	Producer string
	// Owner identifies a configured producer family whose removed collections
	// can be retired without affecting other producers.
	Owner   string
	Samples []Sample
	// Summaries carries collection-level dimensions separately from item history.
	Summaries []Sample
	// Inventory is supplied for successfully collected routes only.
	Inventory map[string][]string
	Timers    *Timers
}

func (s *Store) Record(ctx context.Context, batch Batch) error {
	return s.write(ctx, "samples:"+batch.Producer, func(tx *sql.Tx) error {
		for _, sample := range batch.Samples {
			if err := recordSample(ctx, tx, sample, batch.Owner); err != nil {
				return err
			}
		}
		for collection, items := range batch.Inventory {
			itemsJSON, err := json.Marshal(items)
			if err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, `DELETE FROM items WHERE owner = ? AND collection = ?
				AND item NOT IN (SELECT value FROM json_each(?) WHERE type = 'text')`,
				batch.Owner, collection, string(itemsJSON),
			)
			if err != nil {
				return err
			}
		}
		if batch.Timers != nil {
			return writeTimers(ctx, tx, *batch.Timers)
		}
		return nil
	})
}

type itemState struct {
	healthy            bool
	failures           string
	endedAt, expiresAt int64
}

func (i itemState) changed(sample Sample, failures string) bool {
	return i.healthy != sample.Healthy || i.failures != failures
}

func previousSample(ctx context.Context, tx *sql.Tx, sample Sample) (itemState, error) {
	var previous itemState
	err := tx.QueryRowContext(ctx, `SELECT healthy, failures, sampled_at, expires_at FROM items
		WHERE collection = ? AND item = ?`, sample.Collection, sample.Item,
	).Scan(&previous.healthy, &previous.failures, &previous.endedAt, &previous.expiresAt)
	return previous, err
}

func recordSample(ctx context.Context, tx *sql.Tx, sample Sample, owner string) error {
	if err := validateSample(sample); err != nil {
		return err
	}
	end := sample.EndedAt.UnixNano()
	previous, err := previousSample(ctx, tx, sample)
	first := errors.Is(err, sql.ErrNoRows)
	if err != nil && !first {
		return err
	}
	if !first && end <= previous.endedAt {
		return nil
	}
	failures, err := encodeFailures(sample.Failures)
	if err != nil {
		return err
	}
	if first || previous.changed(sample, failures) || sample.EveryAttempt {
		if err := insertSample(ctx, tx, sample, failures); err != nil {
			return err
		}
	}
	if !first {
		if err := recordCoverage(ctx, tx, sample, previous); err != nil {
			return err
		}
	}
	if err := recordOutcome(ctx, tx, sample); err != nil {
		return err
	}
	return updateItem(ctx, tx, sample, owner, failures)
}

func encodeFailures(failures map[string]string) (string, error) {
	for _, reason := range failures {
		if reason != result.ReasonCode(reason) || result.Healthy(reason) {
			return "", errors.New("invalid sample reason")
		}
	}
	if len(failures) == 0 {
		failures = nil
	}
	data, err := json.Marshal(failures)
	return string(data), err
}

func validateSample(sample Sample) error {
	if sample.Collection == "" || sample.StartedAt.IsZero() ||
		sample.EndedAt.Before(sample.StartedAt) || sample.ValidFor < 0 ||
		(sample.Latency != nil && *sample.Latency < 0) {
		return errors.New("invalid sample")
	}
	return nil
}

func insertSample(ctx context.Context, tx *sql.Tx, sample Sample, failures string) error {
	var timings *string
	if sample.Timings != (result.PhaseTimings{}) {
		data, err := json.Marshal(sample.Timings)
		if err != nil {
			return err
		}
		timings = new(string(data))
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO samples
		(collection, item, started_at, ended_at, healthy, failures, latency_ns, timings)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, sample.Collection, sample.Item, sample.StartedAt.UnixNano(),
		sample.EndedAt.UnixNano(), sample.Healthy, failures, sample.Latency, timings,
	)
	return err
}

func updateItem(ctx context.Context, tx *sql.Tx, sample Sample, owner, failures string) error {
	end := sample.EndedAt.UnixNano()
	var lastFailure *int64
	if !sample.Healthy {
		lastFailure = &end
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO items
		(collection, item, owner, healthy, failures, sampled_at, expires_at, last_failure_at, latency_ns)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (collection, item) DO UPDATE SET
			owner = excluded.owner, healthy = excluded.healthy, failures = excluded.failures,
			sampled_at = excluded.sampled_at,
			expires_at = excluded.expires_at, latency_ns = coalesce(excluded.latency_ns, items.latency_ns),
			last_failure_at = coalesce(excluded.last_failure_at, items.last_failure_at)`,
		sample.Collection, sample.Item, owner, sample.Healthy, failures, end,
		sample.EndedAt.Add(sample.ValidFor).UnixNano(), lastFailure, sample.Latency,
	)
	return err
}

func recordCoverage(ctx context.Context, tx *sql.Tx, sample Sample, previous itemState) error {
	start := fromNS(previous.endedAt)
	end := fromNS(min(previous.expiresAt, sample.EndedAt.UnixNano()))
	for start.Before(end) {
		hour := start.Truncate(time.Hour)
		stop := minTime(hour.Add(time.Hour), end)
		observed := stop.Sub(start).Seconds()
		var healthy float64
		if previous.healthy {
			healthy = observed
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO rollups
			(collection, item, hour, observed_seconds, healthy_seconds, failure_count, latency_count, latency_sum_ns)
			VALUES (?, ?, ?, ?, ?, 0, 0, 0) ON CONFLICT (collection, item, hour) DO UPDATE SET
				observed_seconds = observed_seconds + excluded.observed_seconds,
				healthy_seconds = healthy_seconds + excluded.healthy_seconds`,
			sample.Collection, sample.Item, hour.UnixNano(), observed, healthy,
		)
		if err != nil {
			return err
		}
		start = stop
	}
	return nil
}

func recordOutcome(ctx context.Context, tx *sql.Tx, sample Sample) error {
	var failure, latencyCount int
	if !sample.Healthy {
		failure = 1
	}
	if sample.Latency != nil {
		latencyCount = 1
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO rollups
		(collection, item, hour, observed_seconds, healthy_seconds,
			failure_count, latency_count, latency_sum_ns, latency_min_ns, latency_max_ns)
		VALUES (?, ?, ?, 0, 0, ?, ?, coalesce(?, 0), ?, ?)
		ON CONFLICT (collection, item, hour) DO UPDATE SET
			failure_count = failure_count + excluded.failure_count,
			latency_count = latency_count + excluded.latency_count,
			latency_sum_ns = latency_sum_ns + excluded.latency_sum_ns,
			latency_min_ns = coalesce(min(latency_min_ns, excluded.latency_min_ns), latency_min_ns, excluded.latency_min_ns),
			latency_max_ns = coalesce(max(latency_max_ns, excluded.latency_max_ns), latency_max_ns, excluded.latency_max_ns)`,
		sample.Collection, sample.Item, sample.EndedAt.Truncate(time.Hour).UnixNano(),
		failure, latencyCount, sample.Latency, sample.Latency, sample.Latency,
	)
	return err
}

func fromNS(ns int64) time.Time { return time.Unix(0, ns).UTC() }

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// RetireCollections removes current rows for routes no longer configured by owner.
func (s *Store) RetireCollections(ctx context.Context, owner string, active []string) error {
	return s.write(ctx, "inventory:"+owner, func(tx *sql.Tx) error {
		routes, err := json.Marshal(active)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM items WHERE owner = ?
			AND collection NOT IN (SELECT value FROM json_each(?) WHERE type = 'text')`,
			owner, string(routes),
		)
		return err
	})
}
