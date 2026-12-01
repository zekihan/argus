package store

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestAlertMigrationFromSchemaOne(t *testing.T) {
	path := filepath.Join(t.TempDir(), "argus.db")
	writeSchemaOne(t, path)
	db := openTestStore(t, path, false)
	defer closeTestStore(t, db)
	at := time.Now().UTC()
	if err := db.WriteAlerts(t.Context(), AlertWrite{
		Incidents: []Incident{
			{ID: 1, Collection: "test", Document: json.RawMessage(`{}`), ClosedAt: at},
			{
				ID:         2,
				Collection: "test",
				Document:   json.RawMessage(`{}`),
				ClosedAt:   at,
				Active:     true,
			},
		},
		Notifications: []Notification{{At: at, Kind: "firing", Outcome: "shadow"}},
		Enqueue: []OutboxPart{{
			ID: 1, CreatedAt: at, Kind: "firing", Text: "test", IncidentIDs: []int64{2},
			Effects: json.RawMessage(`{}`),
		}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Prune(t.Context(), at.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if rows, err := db.ActiveIncidents(t.Context()); err != nil || len(rows) != 1 {
		t.Fatal(rows, err)
	}
	if rows, err := db.Notifications(t.Context(), 0, 10); err != nil || len(rows) != 0 {
		t.Fatal(rows, err)
	}
	if rows, err := db.Outbox(
		t.Context(),
	); err != nil || len(rows) != 1 ||
		rows[0].IncidentIDs[0] != 2 {
		t.Fatal(rows, err)
	}
	var minimum int
	if err := db.reader.QueryRowContext(t.Context(), `SELECT value FROM meta WHERE key = ?`, minReaderKey).
		Scan(&minimum); err != nil ||
		minimum != 1 {
		t.Fatal(minimum, err)
	}
}

func writeSchemaOne(t *testing.T, path string) {
	t.Helper()
	previous, err := openDB(path, "rwc")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := previous.ExecContext(t.Context(), migrations[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := previous.ExecContext(t.Context(), `INSERT INTO meta (key, value)
		VALUES ('schemaVersion', '1'), ('minReaderVersion', '1')`); err != nil {
		t.Fatal(err)
	}
	if err := previous.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestOutboxOverflowKeepsIncidentTransition(t *testing.T) {
	db := openTestStore(t, filepath.Join(t.TempDir(), "argus.db"), false)
	defer closeTestStore(t, db)
	now := time.Now()
	parts := make([]OutboxPart, MaxOutboxRows+1)
	for i := range parts {
		parts[i] = OutboxPart{ID: int64(i + 1), Text: "test", CreatedAt: now}
	}
	row := Incident{ID: 1, Collection: "test", Active: true, Document: json.RawMessage(`{}`)}
	err := db.WriteAlerts(t.Context(), AlertWrite{Enqueue: parts, Incidents: []Incident{row}})
	if !errors.Is(err, ErrOutboxFull) {
		t.Fatal(err)
	}
	if rows, err := db.ActiveIncidents(t.Context()); err != nil || len(rows) != 1 {
		t.Fatal(rows, err)
	}
	if rows, err := db.Outbox(t.Context()); err != nil || len(rows) != 0 {
		t.Fatal(rows, err)
	}
}

func TestClosedIncidentStaysActiveWhileReferencedByOutbox(t *testing.T) {
	db := openTestStore(t, filepath.Join(t.TempDir(), "argus.db"), false)
	defer closeTestStore(t, db)
	now := time.Now()
	row := Incident{ID: 1, Collection: "test", ClosedAt: now, Document: json.RawMessage(`{}`)}
	part := OutboxPart{ID: 1, CreatedAt: now, Text: "test", IncidentIDs: []int64{row.ID}}
	if err := db.WriteAlerts(t.Context(), AlertWrite{
		Incidents: []Incident{row}, Enqueue: []OutboxPart{part},
	}); err != nil {
		t.Fatal(err)
	}
	if rows, err := db.ActiveIncidents(t.Context()); err != nil || len(rows) != 1 {
		t.Fatal(rows, err)
	}
	if err := db.WriteAlerts(t.Context(), AlertWrite{
		Incidents: []Incident{row}, Remove: []int64{part.ID},
	}); err != nil {
		t.Fatal(err)
	}
	if rows, err := db.ActiveIncidents(t.Context()); err != nil || len(rows) != 0 {
		t.Fatal(rows, err)
	}
}
