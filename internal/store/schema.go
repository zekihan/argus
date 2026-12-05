package store

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
)

const (
	schemaVersion = 4
	schemaKey     = "schemaVersion"
	minReaderKey  = "minReaderVersion"
	importKey     = "ledgerImportCount"
)

// Append expansions in schema order. Inserts and updates must name their columns
// so older binaries can use tables with new columns that have defaults.
var migrations = [...]string{
	`CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);
	CREATE TABLE ledger (id INTEGER PRIMARY KEY CHECK (id = 1), document TEXT NOT NULL, revision INTEGER NOT NULL);
	INSERT INTO ledger (id, document, revision) VALUES (1, '{"version":2,"entries":{}}', 1);

	CREATE TABLE samples (
		id INTEGER PRIMARY KEY, collection TEXT NOT NULL, item TEXT NOT NULL,
		started_at INTEGER NOT NULL, ended_at INTEGER NOT NULL, healthy INTEGER NOT NULL,
		failures TEXT NOT NULL, latency_ns INTEGER
	);
	CREATE INDEX samples_history ON samples (collection, item, ended_at, id);
	CREATE INDEX samples_retention ON samples (ended_at);

	CREATE TABLE rollups (
		collection TEXT NOT NULL, item TEXT NOT NULL, hour INTEGER NOT NULL,
		observed_seconds REAL NOT NULL, healthy_seconds REAL NOT NULL, failure_count INTEGER NOT NULL,
		latency_count INTEGER NOT NULL, latency_sum_ns REAL NOT NULL, latency_min_ns INTEGER, latency_max_ns INTEGER,
		PRIMARY KEY (collection, item, hour)
	);
	CREATE INDEX rollups_retention ON rollups (hour);

	CREATE TABLE items (
		collection TEXT NOT NULL, item TEXT NOT NULL, owner TEXT NOT NULL,
		healthy INTEGER NOT NULL, failures TEXT NOT NULL, sampled_at INTEGER NOT NULL,
		expires_at INTEGER NOT NULL, last_failure_at INTEGER, latency_ns INTEGER,
		PRIMARY KEY (collection, item)
	);

	CREATE TABLE timers (
		check_name TEXT PRIMARY KEY, observed_at INTEGER NOT NULL, conditions TEXT NOT NULL
	);`,
	`CREATE TABLE incidents (
		id INTEGER PRIMARY KEY, collection TEXT NOT NULL, item TEXT NOT NULL,
		closed_at INTEGER, active INTEGER NOT NULL, document TEXT NOT NULL
	);
	CREATE INDEX incidents_retention ON incidents (closed_at) WHERE active = 0;
	CREATE INDEX incidents_active ON incidents (active, id);

	CREATE TABLE notifications (
		id INTEGER PRIMARY KEY, at INTEGER NOT NULL,
		kind TEXT NOT NULL, outcome TEXT NOT NULL,
		text TEXT NOT NULL, incident_ids TEXT NOT NULL
	);
	CREATE INDEX notifications_retention ON notifications (at);

	CREATE TABLE outbox (
		id INTEGER PRIMARY KEY, created_at INTEGER NOT NULL,
		kind TEXT NOT NULL, quiet INTEGER NOT NULL, text TEXT NOT NULL,
		incident_ids TEXT NOT NULL, effects TEXT NOT NULL
	);
	CREATE INDEX outbox_order ON outbox (created_at, id);`,
	`ALTER TABLE samples ADD COLUMN timings TEXT;`,
	`CREATE TABLE ct_keys (
		pubkey_sha256 TEXT PRIMARY KEY, first_seen_at INTEGER NOT NULL, last_seen_at INTEGER NOT NULL
	);

	CREATE TABLE ct_cursors (
		domain TEXT PRIMARY KEY, after_id TEXT NOT NULL, created_at INTEGER NOT NULL, synced_at INTEGER
	);

	CREATE TABLE ct_issuances (
		cert_sha256 TEXT PRIMARY KEY, issuance_id TEXT NOT NULL, domain TEXT NOT NULL,
		pubkey_sha256 TEXT NOT NULL, issuer TEXT NOT NULL, dns_names TEXT NOT NULL,
		not_before INTEGER NOT NULL, not_after INTEGER NOT NULL, discovered_at INTEGER NOT NULL,
		flagged_at INTEGER
	);
	CREATE INDEX ct_issuances_expiry ON ct_issuances (not_after);`,
}

func readVersion(ctx context.Context, db *sql.DB) (int, error) {
	var exists bool
	err := db.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type = 'table' AND name = 'meta')`,
	).Scan(&exists)
	if err != nil || !exists {
		return 0, err
	}
	var version, minimum int
	err = db.QueryRowContext(ctx, `SELECT version.value, minimum.value
		FROM meta AS version JOIN meta AS minimum ON minimum.key = ? WHERE version.key = ?`,
		minReaderKey, schemaKey,
	).Scan(&version, &minimum)
	if err != nil {
		return 0, err
	}
	if minimum > schemaVersion {
		return 0, ErrUnknownVersion
	}
	if minimum < 1 || version < minimum {
		return 0, errors.New("invalid schema metadata")
	}
	return version, nil
}

func migrate(ctx context.Context, db *sql.DB, from int) error {
	if from >= schemaVersion {
		return nil
	}
	return transact(ctx, db, func(tx *sql.Tx) error {
		for _, migration := range migrations[from:] {
			if _, err := tx.ExecContext(ctx, migration); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO meta (key, value) VALUES (?, ?), (?, '1')
			ON CONFLICT (key) DO UPDATE SET value = excluded.value WHERE meta.key = ?`,
			schemaKey, strconv.Itoa(schemaVersion), minReaderKey, schemaKey,
		)
		return err
	})
}
