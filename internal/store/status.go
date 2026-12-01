package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"
)

type ItemDay struct {
	Index, Day                      int
	ObservedSeconds, HealthySeconds float64
	Failures24h                     int
	LastFailureAt                   *time.Time
	Latency                         *time.Duration
}

// ItemDays reads only the requested keys and their bounded hourly rollups.
// Each day is a 24-bucket band, oldest first, ending in the current hour.
func (s *Store) ItemDays(ctx context.Context, keys []ItemKey, now time.Time) ([]ItemDay, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	encoded, err := json.Marshal(keys)
	if err != nil {
		return nil, errRead
	}
	hour := now.Truncate(time.Hour)
	const day = 24 * time.Hour
	first := hour.Add(time.Hour - 7*day)
	return readRows(ctx, s.reader, scanItemDay, `
		WITH wanted AS (
			SELECT key AS idx, value->>'collection' AS collection, value->>'item' AS item
			FROM json_each(?)
		)
		SELECT w.idx, coalesce((r.hour - ?) / ?, 0),
			coalesce(sum(r.observed_seconds), 0), coalesce(sum(r.healthy_seconds), 0),
			sum(CASE WHEN r.hour >= ? THEN r.failure_count ELSE 0 END), i.last_failure_at, i.latency_ns
		FROM wanted w
		LEFT JOIN items i USING (collection, item)
		LEFT JOIN rollups r ON r.collection = w.collection AND r.item = w.item AND r.hour BETWEEN ? AND ?
		GROUP BY 1, 2, i.last_failure_at, i.latency_ns`,
		string(encoded), first.UnixNano(), day.Nanoseconds(),
		hour.Add(time.Hour-day).UnixNano(), first.UnixNano(), hour.UnixNano())
}

func scanItemDay(rows *sql.Rows) (ItemDay, error) {
	var row ItemDay
	var last sql.NullInt64
	err := rows.Scan(&row.Index, &row.Day, &row.ObservedSeconds, &row.HealthySeconds,
		&row.Failures24h, &last, &row.Latency)
	if last.Valid {
		row.LastFailureAt = new(fromNS(last.Int64))
	}
	return row, err
}

func (s *Store) Incident(ctx context.Context, id int64) ([]Incident, error) {
	return readRows(
		ctx,
		s.reader,
		scanIncident,
		`SELECT id, collection, item, closed_at, active, document
		FROM incidents WHERE id = ?`,
		id,
	)
}

// RecentIncidents reads closed incidents whose delivery has finished.
func (s *Store) RecentIncidents(
	ctx context.Context, since time.Time, before *SampleCursor, limit int,
) ([]Incident, error) {
	query, args := recentIncidentsQuery(since, before, limit)
	return readRows(ctx, s.reader, scanIncident, query, args...)
}

func recentIncidentsQuery(since time.Time, before *SampleCursor, limit int) (string, []any) {
	query := `SELECT id, collection, item, closed_at, active, document
		FROM incidents INDEXED BY incidents_retention WHERE active = 0 AND closed_at >= ?`
	args := []any{since.UnixNano()}
	if before != nil {
		query += ` AND (closed_at, id) < (?, ?)`
		args = append(args, before.EndedAt.UnixNano(), before.ID)
	}
	query += ` ORDER BY closed_at DESC, id DESC LIMIT ?`
	return query, append(args, pageRows(limit))
}

// RecentNotifications excludes message bodies from the status page read.
func (s *Store) RecentNotifications(
	ctx context.Context, since time.Time, before *SampleCursor, limit int,
) ([]NotificationRow, error) {
	query := `SELECT id, at, kind, outcome, '', incident_ids FROM notifications WHERE at >= ?`
	args := []any{since.UnixNano()}
	if before != nil {
		query += ` AND (at, id) < (?, ?)`
		args = append(args, before.EndedAt.UnixNano(), before.ID)
	}
	query += ` ORDER BY at DESC, id DESC LIMIT ?`
	return readRows(ctx, s.reader, scanNotification, query, append(args, pageRows(limit))...)
}
