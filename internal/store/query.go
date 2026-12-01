package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/zekihan/argus/internal/result"
)

const MaxPageRows = 500

type SampleCursor struct {
	EndedAt time.Time
	ID      int64
}

type SampleRow struct {
	SampleCursor

	StartedAt time.Time
	Healthy   bool
	Failures  map[string]string
	Latency   *time.Duration
	Timings   result.PhaseTimings
}

type Rollup struct {
	Hour                            time.Time
	ObservedSeconds, HealthySeconds float64
	FailureCount, LatencyCount      int
	LatencySumNS                    float64
	LatencyMin, LatencyMax          *time.Duration
}

type ItemKey struct {
	Collection string `json:"collection"`
	Item       string `json:"item"`
}

type CurrentItem struct {
	ItemKey

	Healthy       bool
	Failures      map[string]string
	SampledAt     time.Time
	LastFailureAt *time.Time
	Latency       *time.Duration
}

func pageRows(limit int) int {
	if limit <= 0 {
		return MaxPageRows
	}
	return min(limit, MaxPageRows)
}

// History returns newest first. To continue, pass the last row's cursor.
func (s *Store) History(
	ctx context.Context, key ItemKey, before *SampleCursor, limit int,
) ([]SampleRow, error) {
	return s.HistorySince(ctx, key, time.Time{}, before, limit)
}

// HistorySince excludes retained transition samples older than the display window.
func (s *Store) HistorySince(
	ctx context.Context, key ItemKey, since time.Time, before *SampleCursor, limit int,
) ([]SampleRow, error) {
	query := `SELECT id, started_at, ended_at, healthy, failures, latency_ns, timings FROM samples
		WHERE collection = ? AND item = ?`
	args := []any{key.Collection, key.Item}
	if !since.IsZero() {
		query += ` AND ended_at >= ?`
		args = append(args, since.UnixNano())
	}
	if before != nil {
		query += ` AND (ended_at, id) < (?, ?)`
		args = append(args, before.EndedAt.UnixNano(), before.ID)
	}
	query += ` ORDER BY ended_at DESC, id DESC LIMIT ?`
	return readRows(ctx, s.reader, scanSample, query, append(args, pageRows(limit))...)
}

func scanSample(rows *sql.Rows) (SampleRow, error) {
	var row SampleRow
	var start, end int64
	var failures string
	var timings sql.NullString
	err := rows.Scan(&row.ID, &start, &end, &row.Healthy, &failures, &row.Latency, &timings)
	if err == nil {
		err = json.Unmarshal([]byte(failures), &row.Failures)
	}
	if err == nil && timings.Valid {
		err = json.Unmarshal([]byte(timings.String), &row.Timings)
	}
	row.StartedAt, row.EndedAt = fromNS(start), fromNS(end)
	return row, err
}

// Rollups returns newest hours first, excluding before. Pass zero time for
// the initial page.
func (s *Store) Rollups(
	ctx context.Context, key ItemKey, before time.Time, limit int,
) ([]Rollup, error) {
	query := `SELECT hour, observed_seconds, healthy_seconds, failure_count, latency_count,
		latency_sum_ns, latency_min_ns, latency_max_ns FROM rollups WHERE collection = ? AND item = ?`
	args := []any{key.Collection, key.Item}
	if !before.IsZero() {
		query += ` AND hour < ?`
		args = append(args, before.UnixNano())
	}
	query += ` ORDER BY hour DESC LIMIT ?`
	return readRows(ctx, s.reader, scanRollup, query, append(args, pageRows(limit))...)
}

func scanRollup(rows *sql.Rows) (Rollup, error) {
	var row Rollup
	var hour int64
	err := rows.Scan(&hour, &row.ObservedSeconds, &row.HealthySeconds, &row.FailureCount,
		&row.LatencyCount, &row.LatencySumNS, &row.LatencyMin, &row.LatencyMax,
	)
	row.Hour = fromNS(hour)
	return row, err
}

// Items returns current items in key order. To continue, pass the last row's key.
func (s *Store) Items(ctx context.Context, after ItemKey, limit int) ([]CurrentItem, error) {
	return readRows(
		ctx,
		s.reader,
		scanItem,
		`SELECT collection, item, healthy, failures, sampled_at,
		last_failure_at, latency_ns FROM items WHERE (collection, item) > (?, ?)
		ORDER BY collection, item LIMIT ?`,
		after.Collection,
		after.Item,
		pageRows(limit),
	)
}

func scanItem(rows *sql.Rows) (CurrentItem, error) {
	var row CurrentItem
	var sampledAt int64
	var lastFailureAt sql.NullInt64
	var failures string
	err := rows.Scan(&row.Collection, &row.Item, &row.Healthy, &failures,
		&sampledAt, &lastFailureAt, &row.Latency,
	)
	if err == nil {
		err = json.Unmarshal([]byte(failures), &row.Failures)
	}
	row.SampledAt = fromNS(sampledAt)
	if lastFailureAt.Valid {
		row.LastFailureAt = new(fromNS(lastFailureAt.Int64))
	}
	return row, err
}

func readRows[T any](
	ctx context.Context, db *sql.DB, scan func(*sql.Rows) (T, error), query string, args ...any,
) ([]T, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, errRead
	}
	defer func() { _ = rows.Close() }()
	var out []T
	for rows.Next() {
		row, err := scan(rows)
		if err != nil {
			return nil, errRead
		}
		out = append(out, row)
	}
	if rows.Err() != nil {
		return nil, errRead
	}
	return out, nil
}
