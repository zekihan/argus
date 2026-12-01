package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

const (
	AlertModePrefix    = "alert.mode."
	TelegramKey        = "alert.telegram.key"
	TelegramHash       = "alert.telegram.fingerprint"
	WeeklyMessage      = "alert.telegram.weekly"
	LastSuccessfulSend = "alert.telegram.lastSuccess"
	MaxOutboxRows      = 200
)

// Incident stores the engine document alongside its bounded query coordinates.
// A closed incident stays active until all of its delivery work has finished.
type Incident struct {
	ID               int64
	Collection, Item string
	ClosedAt         time.Time
	Active           bool
	Document         json.RawMessage
}

type Notification struct {
	At            time.Time
	Kind, Outcome string
	Text          string
	IncidentIDs   []int64
}

type OutboxPart struct {
	ID          int64
	CreatedAt   time.Time
	Kind        string
	Quiet       bool
	Text        string
	IncidentIDs []int64
	Effects     json.RawMessage

	InvalidIncidentIDs bool
}

// ErrOutboxFull means the incident state was committed and the outbox update
// was deferred. The caller can compact its queue and retry.
var ErrOutboxFull = errors.New("store: outbox_full")

// A part with an undecodable ID list is replayed as text without references.
const outboxReferences = `SELECT ref.value FROM outbox AS part,
	json_each(CASE WHEN json_valid(part.incident_ids) THEN
		CASE WHEN json_type(part.incident_ids) = 'array' AND NOT EXISTS (
			SELECT 1 FROM json_each(part.incident_ids) AS member
			WHERE member.type != 'null' AND (member.type != 'integer' OR typeof(member.value) != 'integer')
		) THEN part.incident_ids END
	END) AS ref WHERE ref.type = 'integer'`

// AlertWrite commits related engine state, outbox parts, delivery
// acknowledgements and private metadata together.
type AlertWrite struct {
	Incidents     []Incident
	Notifications []Notification
	Enqueue       []OutboxPart
	Remove        []int64
	Meta          map[string]string
}

func (s *Store) WriteAlerts(ctx context.Context, update AlertWrite) error {
	var overflow bool
	err := s.write(ctx, "alerts", func(tx *sql.Tx) error {
		accepted, err := updateOutbox(ctx, tx, update.Remove, update.Enqueue)
		if err != nil {
			return err
		}
		overflow = !accepted
		for _, incident := range update.Incidents {
			if err := writeIncident(ctx, tx, incident); err != nil {
				return err
			}
		}
		if overflow {
			return nil
		}
		for _, notice := range update.Notifications {
			if err := writeNotification(ctx, tx, notice); err != nil {
				return err
			}
		}
		for key, value := range update.Meta {
			if _, err := tx.ExecContext(ctx, `INSERT INTO meta (key, value) VALUES (?, ?)
				ON CONFLICT (key) DO UPDATE SET value = excluded.value`, key, value); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil && overflow {
		return ErrOutboxFull
	}
	return err
}

func writeIncident(ctx context.Context, tx *sql.Tx, row Incident) error {
	var closed *int64
	if !row.ClosedAt.IsZero() {
		closed = new(row.ClosedAt.UnixNano())
	}
	if !row.Active {
		if err := tx.QueryRowContext(ctx, `SELECT ? IN (`+outboxReferences+`)`, row.ID).
			Scan(&row.Active); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO incidents
		(id, collection, item, closed_at, active, document) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET closed_at = excluded.closed_at,
			active = excluded.active, document = excluded.document`,
		row.ID, row.Collection, row.Item, closed, row.Active, string(row.Document))
	return err
}

func writeNotification(ctx context.Context, tx *sql.Tx, notice Notification) error {
	ids, err := json.Marshal(notice.IncidentIDs)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO notifications
		(at, kind, outcome, text, incident_ids) VALUES (?, ?, ?, ?, ?)`,
		notice.At.UnixNano(), notice.Kind, notice.Outcome, notice.Text, string(ids))
	return err
}

func updateOutbox(
	ctx context.Context, tx *sql.Tx, remove []int64, parts []OutboxPart,
) (bool, error) {
	if len(parts) == 0 {
		return true, writeOutbox(ctx, tx, remove, nil)
	}
	if _, err := tx.ExecContext(ctx, "SAVEPOINT bounded_outbox"); err != nil {
		return false, err
	}
	err := writeOutbox(ctx, tx, remove, parts)
	overflow := errors.Is(err, ErrOutboxFull)
	if overflow {
		_, err = tx.ExecContext(ctx, "ROLLBACK TO bounded_outbox")
	}
	if err != nil {
		return false, err
	}
	_, err = tx.ExecContext(ctx, "RELEASE bounded_outbox")
	return !overflow, err
}

func writeOutbox(ctx context.Context, tx *sql.Tx, remove []int64, parts []OutboxPart) error {
	for _, id := range remove {
		if _, err := tx.ExecContext(ctx, `DELETE FROM outbox WHERE id = ?`, id); err != nil {
			return err
		}
	}
	for _, part := range parts {
		ids, err := json.Marshal(part.IncidentIDs)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO outbox
			(id, created_at, kind, quiet, text, incident_ids, effects) VALUES (?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (id) DO UPDATE SET kind = excluded.kind, quiet = excluded.quiet,
				text = excluded.text, incident_ids = excluded.incident_ids, effects = excluded.effects`,
			part.ID, part.CreatedAt.UnixNano(), part.Kind, part.Quiet, part.Text, string(ids),
			string(part.Effects))
		if err != nil {
			return err
		}
	}
	if len(parts) == 0 {
		return nil
	}
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM outbox`).Scan(&count); err != nil {
		return err
	}
	if count > MaxOutboxRows {
		return ErrOutboxFull
	}
	return nil
}

// ActiveIncidents includes closed incidents with unfinished delivery work.
func (s *Store) ActiveIncidents(ctx context.Context) ([]Incident, error) {
	return readRows(ctx, s.reader, scanIncident,
		`SELECT id, collection, item, closed_at, active, document
		FROM incidents WHERE active = 1 ORDER BY id`)
}

// OutboxIncidents includes incident documents referenced by stored parts,
// including rows an older evaluator may have marked inactive.
func (s *Store) OutboxIncidents(ctx context.Context) ([]Incident, error) {
	return readRows(ctx, s.reader, scanIncident,
		`SELECT id, collection, item, closed_at, active, document
		FROM incidents WHERE id IN (`+outboxReferences+`) ORDER BY id`)
}

func scanIncident(rows *sql.Rows) (Incident, error) {
	var row Incident
	var closed sql.NullInt64
	var document string
	err := rows.Scan(&row.ID, &row.Collection, &row.Item, &closed, &row.Active, &document)
	if closed.Valid {
		row.ClosedAt = fromNS(closed.Int64)
	}
	row.Document = json.RawMessage(document)
	return row, err
}

func (s *Store) Outbox(ctx context.Context) ([]OutboxPart, error) {
	return readRows(ctx, s.reader, scanPart,
		`SELECT id, created_at, kind, quiet, text, incident_ids, effects
		FROM outbox ORDER BY created_at, id LIMIT ?`, MaxOutboxRows)
}

func scanPart(rows *sql.Rows) (OutboxPart, error) {
	var row OutboxPart
	var created int64
	var ids, effects string
	if err := rows.Scan(
		&row.ID,
		&created,
		&row.Kind,
		&row.Quiet,
		&row.Text,
		&ids,
		&effects,
	); err != nil {
		return row, err
	}
	row.CreatedAt = fromNS(created)
	row.Effects = json.RawMessage(effects)
	row.InvalidIncidentIDs = json.Unmarshal([]byte(ids), &row.IncidentIDs) != nil
	if row.InvalidIncidentIDs {
		row.IncidentIDs, row.Effects = nil, nil
	}
	return row, nil
}

func (s *Store) AlertMeta(ctx context.Context) (map[string]string, error) {
	rows, err := readRows(
		ctx,
		s.reader,
		scanMeta,
		`SELECT key, value FROM meta WHERE key GLOB 'alert.*'`,
	)
	if err != nil {
		return nil, err
	}
	meta := make(map[string]string, len(rows))
	for _, row := range rows {
		meta[row[0]] = row[1]
	}
	return meta, nil
}

func scanMeta(rows *sql.Rows) ([2]string, error) {
	var row [2]string
	err := rows.Scan(&row[0], &row[1])
	return row, err
}

// Notifications reads an ascending page of notification history after id.
func (s *Store) Notifications(
	ctx context.Context,
	after int64,
	limit int,
) ([]NotificationRow, error) {
	return readRows(
		ctx,
		s.reader,
		scanNotification,
		`SELECT id, at, kind, outcome, text, incident_ids
		FROM notifications WHERE id > ? ORDER BY id LIMIT ?`,
		after,
		pageRows(limit),
	)
}

type NotificationRow struct {
	Notification

	ID int64
}

func scanNotification(rows *sql.Rows) (NotificationRow, error) {
	var row NotificationRow
	var at int64
	var ids string
	if err := rows.Scan(&row.ID, &at, &row.Kind, &row.Outcome, &row.Text, &ids); err != nil {
		return row, err
	}
	row.At = fromNS(at)
	return row, json.Unmarshal([]byte(ids), &row.IncidentIDs)
}
