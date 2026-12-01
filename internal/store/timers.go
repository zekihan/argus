package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

type Timers struct {
	Check      string
	ObservedAt time.Time
	Since      map[string]time.Time
}

func (s *Store) LoadTimers(ctx context.Context, check string) (Timers, error) {
	var at int64
	var conditions string
	err := s.reader.QueryRowContext(ctx,
		`SELECT observed_at, conditions FROM timers WHERE check_name = ?`, check,
	).Scan(&at, &conditions)
	if errors.Is(err, sql.ErrNoRows) {
		return Timers{}, nil
	}
	if err != nil {
		return Timers{}, errRead
	}
	timers := Timers{Check: check, ObservedAt: fromNS(at)}
	if err := json.Unmarshal([]byte(conditions), &timers.Since); err != nil {
		return Timers{}, errRead
	}
	return timers, nil
}

func writeTimers(ctx context.Context, tx *sql.Tx, timers Timers) error {
	conditions, err := json.Marshal(timers.Since)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO timers (check_name, observed_at, conditions)
		VALUES (?, ?, ?) ON CONFLICT (check_name) DO UPDATE SET
			observed_at = excluded.observed_at, conditions = excluded.conditions`,
		timers.Check, timers.ObservedAt.UnixNano(), string(conditions),
	)
	return err
}
