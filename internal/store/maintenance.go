package store

import (
	"context"
	"database/sql"
	"os"
	"time"

	"github.com/zekihan/go-commons/metrics"
)

// Maintain prunes on startup and hourly, then refreshes the size and row gauges.
func (s *Store) Maintain(ctx context.Context, retentionDays int, reg *metrics.Registry) {
	tick := time.NewTicker(time.Hour)
	defer tick.Stop()
	for ctx.Err() == nil {
		now := time.Now().UTC()
		// Prune records its own write health and metrics.
		//nolint:errcheck // Maintenance retries at the next tick.
		_ = s.Prune(ctx, now.AddDate(0, 0, -retentionDays))
		if reg != nil {
			s.observeMetrics(ctx, reg)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (s *Store) Prune(ctx context.Context, cutoff time.Time) error {
	return s.write(ctx, "retention", func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(
			ctx,
			`DELETE FROM samples WHERE ended_at < ?`,
			cutoff.UnixNano(),
		); err != nil {
			return err
		}
		_, err := tx.ExecContext(
			ctx,
			`DELETE FROM rollups WHERE hour < ?`,
			cutoff.Truncate(time.Hour).UnixNano(),
		)
		return err
	})
}

func (s *Store) observeMetrics(ctx context.Context, reg *metrics.Registry) {
	var bytes int64
	for _, path := range []string{s.path, s.path + "-wal", s.path + "-shm"} {
		if info, err := os.Stat(path); err == nil {
			bytes += info.Size()
		}
	}
	reg.Gauge("argus_store_size_bytes", nil).Set(float64(bytes))
	for _, table := range [...]string{"samples", "rollups", "items", "ledger", "meta", "timers"} {
		var count int64
		// Table identifiers are fixed literals, never data or configuration.
		if err := s.reader.QueryRowContext(ctx, "SELECT count(*) FROM "+table).
			Scan(&count); err == nil {
			reg.Gauge("argus_store_rows", metrics.Labels{"table": table}).Set(float64(count))
		}
	}
}
