package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"

	"github.com/zekihan/argus/internal/result"
	"github.com/zekihan/argus/internal/state"
)

const importPending = "import_pending"

var (
	errConflict = errors.New("store: ledger_conflict")
	errImport   = errors.New("store: import_failed")
)

func (s *Store) loadImportStatus(ctx context.Context, required bool) error {
	var count int
	err := s.reader.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, importKey).
		Scan(&count)
	switch {
	case err == nil && count >= 0 && count <= state.MaxEntries:
		s.health.LedgerImport, s.health.ImportedEntries = result.OK, &count
	case errors.Is(err, sql.ErrNoRows):
		if required {
			s.health.LedgerImport = importPending
		}
	default:
		return errRead
	}
	return nil
}

// LedgerImported reports whether no import is pending: either none is
// configured or one has committed.
func (s *Store) LedgerImported() bool {
	status := s.Health().LedgerImport
	return status == result.NA || result.Healthy(status)
}

// ImportLedger reads the source only before the first committed import.
func (s *Store) ImportLedger(ctx context.Context, source state.Backend) (int, bool, error) {
	s.imports.Lock()
	defer s.imports.Unlock()
	if result.Healthy(s.Health().LedgerImport) {
		return 0, false, nil
	}
	document, count, err := importDocument(ctx, source)
	if err != nil {
		s.mu.Lock()
		s.health.LedgerImport = "import_failed"
		s.mu.Unlock()
		return 0, false, err
	}
	err = s.write(ctx, "import", func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`UPDATE ledger SET document = ?, revision = revision + 1 WHERE id = 1`, document,
		)
		if err != nil {
			return err
		}
		rows, err := res.RowsAffected()
		if err != nil || rows != 1 {
			return errImport
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO meta (key, value) VALUES (?, ?)`,
			importKey, strconv.Itoa(count),
		)
		return err
	})
	if err != nil {
		return 0, false, err
	}
	s.mu.Lock()
	s.health.LedgerImport, s.health.ImportedEntries = result.OK, &count
	s.mu.Unlock()
	return count, true, nil
}

func importDocument(ctx context.Context, source state.Backend) (string, int, error) {
	data, present, _, err := source.Read(ctx)
	if errors.Is(err, state.ErrMissing) {
		return `{"version":2,"entries":{}}`, 0, nil
	}
	if err != nil || !present {
		return "", 0, errImport
	}
	entries, err := state.Decode([]byte(data))
	if err != nil {
		return "", 0, errImport
	}
	return data, len(entries), nil
}

// Read implements state.Backend. A single row read takes a ledger snapshot,
// including its revision, without blocking the sample writer.
func (s *Store) Read(ctx context.Context) (string, bool, string, error) {
	if !result.Healthy(s.Health().LedgerImport) {
		return "", false, "", errImport
	}
	var document string
	var revision int64
	err := s.reader.QueryRowContext(ctx, `SELECT document, revision FROM ledger WHERE id = 1`).
		Scan(&document, &revision)
	if err != nil {
		return "", false, "", errRead
	}
	return document, true, strconv.FormatInt(revision, 10), nil
}

// Write implements state.Backend, keeping the check's conditional write and
// read-back semantics.
func (s *Store) Write(ctx context.Context, data, version string) (string, error) {
	if !result.Healthy(s.Health().LedgerImport) {
		return "", errImport
	}
	if _, err := state.Decode([]byte(data)); err != nil {
		return "", err
	}
	revision, err := strconv.ParseInt(version, 10, 64)
	if err != nil {
		return "", state.ErrNotLoaded
	}
	err = s.write(ctx, "ledger", func(tx *sql.Tx) error {
		updated, err := tx.ExecContext(ctx,
			`UPDATE ledger SET document = ?, revision = revision + 1 WHERE id = 1 AND revision = ?`,
			data, revision,
		)
		if err != nil {
			return err
		}
		count, err := updated.RowsAffected()
		if err == nil && count != 1 {
			return errConflict
		}
		return err
	})
	if err != nil {
		return "", err
	}
	return strconv.FormatInt(revision+1, 10), nil
}

func (s *Store) LedgerSnapshot(ctx context.Context) (json.RawMessage, error) {
	data, _, _, err := s.Read(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := state.Decode([]byte(data)); err != nil {
		return nil, err
	}
	return json.RawMessage(data), nil
}
