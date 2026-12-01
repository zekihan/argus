package store

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func openTestStore(t *testing.T, path string, requireImport bool) *Store {
	t.Helper()
	db, err := Open(t.Context(), path, requireImport, nil)
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func closeTestStore(t *testing.T, db *Store) {
	t.Helper()
	if err := db.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func execTestSQL(t *testing.T, db *Store, query string, args ...any) {
	t.Helper()
	if _, err := db.writer.ExecContext(t.Context(), query, args...); err != nil {
		t.Fatal(err)
	}
}

func TestMigrateEmptyFileAndCheckpoint(t *testing.T) {
	path := filepath.Join(t.TempDir(), "argus ? _pragma=ignored.db")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	db := openTestStore(t, path, false)
	for pragma, expected := range map[string]string{
		"journal_mode": "wal", "synchronous": "2", "temp_store": "2", "busy_timeout": "2000",
	} {
		var value string
		if err := db.writer.QueryRowContext(t.Context(), "PRAGMA "+pragma).
			Scan(&value); err != nil ||
			value != expected {
			t.Fatal(pragma, value, err)
		}
	}
	if db.writer.Stats().MaxOpenConnections != 1 || db.Health().SchemaVersion != schemaVersion {
		t.Fatal(db.writer.Stats(), db.Health())
	}
	var tables int
	if err := db.reader.QueryRowContext(t.Context(),
		`SELECT count(*) FROM sqlite_schema WHERE type = 'table' AND
		name IN ('meta', 'ledger', 'samples', 'rollups', 'items', 'timers')`,
	).Scan(&tables); err != nil || tables != 6 {
		t.Fatal(tables, err)
	}
	closeTestStore(t, db)

	// The final checkpoint leaves committed pages in the main file.
	reader, err := openDB(path, "ro", "query_only(1)")
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if got, err := readVersion(t.Context(), reader); err != nil || got != schemaVersion {
		t.Fatal(got, err)
	}
	if info, err := os.Stat(path + "-wal"); err == nil && info.Size() != 0 {
		t.Fatal("shutdown left a nonempty WAL")
	}
}

func TestFutureMinimumReaderDoesNotTouchDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "argus.db")
	db := openTestStore(t, path, false)
	defer closeTestStore(t, db)

	// Leave the new metadata committed in the WAL, ahead of the main file.
	execTestSQL(t, db, `UPDATE meta SET value = ? WHERE key IN (?, ?)`,
		schemaVersion+1, schemaKey, minReaderKey,
	)
	mainBefore, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	walBefore, err := os.ReadFile(path + "-wal")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Open(t.Context(), path, false, nil); !errors.Is(err, ErrUnknownVersion) {
		t.Fatal("incompatible schema opened", err)
	}
	mainAfter, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	walAfter, err := os.ReadFile(path + "-wal")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(mainBefore, mainAfter) || !bytes.Equal(walBefore, walAfter) {
		t.Fatal("incompatible open changed committed files")
	}
}

func TestCompatibleFutureSchemaReadsAndWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "argus.db")
	db := openTestStore(t, path, false)
	execTestSQL(t, db, `ALTER TABLE samples ADD COLUMN extra TEXT NOT NULL DEFAULT 'future';
		CREATE TABLE extra (value TEXT); INSERT INTO extra (value) VALUES ('survives')`,
	)
	execTestSQL(t, db, `UPDATE meta SET value = ? WHERE key = ?`, schemaVersion+1, schemaKey)
	closeTestStore(t, db)

	db = openTestStore(t, path, false)
	defer closeTestStore(t, db)
	now := time.Now()
	sample := Sample{
		Collection: "probes",
		Item:       "test",
		StartedAt:  now,
		EndedAt:    now,
		Healthy:    true,
	}
	if err := db.Record(
		t.Context(),
		Batch{Producer: "probe", Samples: []Sample{sample}},
	); err != nil {
		t.Fatal(err)
	}
	if db.Health().SchemaVersion != schemaVersion+1 {
		t.Fatal("a compatible downgrade rewrote the schema version")
	}
	query := `SELECT extra.value, samples.extra FROM extra CROSS JOIN samples`
	var table, column string
	if err := db.reader.QueryRowContext(t.Context(), query).Scan(&table, &column); err != nil ||
		table != "survives" || column != "future" {
		t.Fatal(table, column, err)
	}
}
