// Package store persists Argus history, check timers and the pgBackRest ledger.
package store

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"sync"
	"time"

	"github.com/zekihan/go-commons/metrics"

	_ "modernc.org/sqlite" // Register the pure-Go SQLite driver.

	"github.com/zekihan/argus/internal/result"
)

var (
	ErrUnknownVersion = errors.New("store: unknown_version")
	errOpen           = errors.New("store: open_failed")
	errMigration      = errors.New("store: migration_failed")
	errWrite          = errors.New("store: unpersisted")
	errRead           = errors.New("store: read_failed")
	errCheckpoint     = errors.New("store: checkpoint_failed")
)

const Unpersisted = "unpersisted"

type Store struct {
	writer, reader *sql.DB
	path           string

	imports sync.Mutex
	writes  sync.Mutex
	mu      sync.RWMutex
	health  Health
	failed  map[string]struct{}
	errors  *metrics.Counter
}

type Health struct {
	Open            string    `json:"open"`
	Migrations      string    `json:"migrations"`
	SchemaVersion   int       `json:"schemaVersion"`
	LastWriteAt     time.Time `json:"lastWriteAt,omitzero"`
	LastWrite       string    `json:"lastWrite"`
	LedgerImport    string    `json:"ledgerImport"`
	ImportedEntries *int      `json:"importedEntries,omitempty"`
}

func (s *Store) Health() Health {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := s.health
	if out.ImportedEntries != nil {
		count := *out.ImportedEntries
		out.ImportedEntries = &count
	}
	return out
}

func (h Health) Result() string {
	for _, status := range []string{h.Open, h.Migrations, h.LastWrite, h.LedgerImport} {
		if !result.Healthy(status) {
			return status
		}
	}
	return result.OK
}

// Open checks compatibility through a read-only connection before applying any
// persistent pragma or migration.
func Open(
	ctx context.Context,
	path string,
	requireImport bool,
	reg *metrics.Registry,
) (*Store, error) {
	from, err := existingVersion(ctx, path)
	if err != nil {
		return nil, err
	}
	writer, err := openDB(path, "rwc", "journal_mode(WAL)", "synchronous(FULL)")
	if err != nil {
		return nil, errOpen
	}
	writer.SetMaxOpenConns(1)
	if err := writer.PingContext(ctx); err != nil {
		_ = writer.Close()
		return nil, errOpen
	}
	if err := migrate(ctx, writer, from); err != nil {
		_ = writer.Close()
		return nil, errMigration
	}
	reader, err := openDB(path, "ro")
	if err != nil {
		_ = writer.Close()
		return nil, errOpen
	}
	reader.SetMaxOpenConns(4)
	db := &Store{
		writer: writer, reader: reader, path: path,
		health: Health{
			Open: result.OK, Migrations: result.OK, SchemaVersion: max(from, schemaVersion),
			LastWrite: result.NA, LedgerImport: result.NA,
		},
		failed: map[string]struct{}{},
	}
	if err := db.loadImportStatus(ctx, requireImport); err != nil {
		_ = reader.Close()
		_ = writer.Close()
		return nil, err
	}
	if reg != nil {
		db.errors = reg.Counter("argus_store_write_errors_total", nil)
	}
	return db, nil
}

func existingVersion(ctx context.Context, path string) (int, error) {
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return 0, nil
	} else if err != nil {
		return 0, errOpen
	}
	db, err := openDB(path, "ro")
	if err != nil {
		return 0, errOpen
	}
	defer func() { _ = db.Close() }()
	version, err := readVersion(ctx, db)
	switch {
	case errors.Is(err, ErrUnknownVersion):
		return 0, ErrUnknownVersion
	case err != nil:
		return 0, errOpen
	default:
		return version, nil
	}
}

func openDB(path, mode string, pragmas ...string) (*sql.DB, error) {
	u := url.URL{Scheme: "file", Path: path}
	q := url.Values{"mode": {mode}, "_pragma": {"busy_timeout(2000)", "temp_store(MEMORY)"}}
	q["_pragma"] = append(q["_pragma"], pragmas...)
	u.RawQuery = q.Encode()
	return sql.Open("sqlite", u.String())
}

// Close runs a full checkpoint after the readers and producers have drained.
func (s *Store) Close(ctx context.Context) error {
	readErr := s.reader.Close()
	var busy, frames, checkpointed int
	checkpointErr := s.writer.QueryRowContext(ctx, `PRAGMA wal_checkpoint(FULL)`).
		Scan(&busy, &frames, &checkpointed)
	if writeErr := s.writer.Close(); readErr != nil || checkpointErr != nil || busy != 0 ||
		writeErr != nil {
		return errCheckpoint
	}
	return nil
}

func (s *Store) write(ctx context.Context, operation string, change func(*sql.Tx) error) error {
	s.writes.Lock()
	defer s.writes.Unlock()
	err := transact(ctx, s.writer, change)
	if errors.Is(err, errConflict) {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		s.failed[operation] = struct{}{}
		if s.errors != nil {
			s.errors.Inc()
		}
		s.health.LastWrite = Unpersisted
		return errWrite
	}
	delete(s.failed, operation)
	s.health.LastWriteAt = time.Now().UTC()
	if len(s.failed) == 0 {
		s.health.LastWrite = result.OK
	}
	return nil
}

func transact(ctx context.Context, db *sql.DB, change func(*sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	//nolint:errcheck // A completed transaction has already committed or reported its error.
	defer tx.Rollback()
	if err := change(tx); err != nil {
		return err
	}
	return tx.Commit()
}
