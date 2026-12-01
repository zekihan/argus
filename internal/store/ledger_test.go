package store

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/zekihan/argus/internal/kube"
	"github.com/zekihan/argus/internal/state"
)

const emptyLedger = `{"version":2,"entries":{}}`

func importedFixture(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "state", "testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func configMapFixture(t *testing.T, value string, requests *atomic.Int32) *state.ConfigMap {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodGet ||
			r.URL.Path != "/api/v1/namespaces/argus/configmaps/argus-state" {
			t.Error(r.Method, r.URL.Path)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if value == "" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if err := json.NewEncoder(w).Encode(map[string]any{
			"data":     map[string]string{state.Key: value},
			"metadata": map[string]string{"resourceVersion": "1"},
		}); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(srv.Close)
	return &state.ConfigMap{
		Client:    &kube.Client{BaseURL: srv.URL, HTTP: srv.Client()},
		Namespace: "argus",
		Name:      "argus-state",
	}
}

func TestImportLedgerVersionsAndMissingConfigMap(t *testing.T) {
	for _, tc := range []struct {
		name, document string
		entries        int
	}{
		{"v1", importedFixture(t, "backrestwatch-v1.json"), 1},
		{"v2", importedFixture(t, "backrestwatch-v2.json"), 20},
		{"404", "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "argus.db")
			db := openTestStore(t, path, true)
			if _, err := db.LedgerSnapshot(t.Context()); err == nil {
				t.Fatal("snapshot exposed a ledger before its import")
			}
			var requests atomic.Int32
			source := configMapFixture(t, tc.document, &requests)
			count, imported, err := db.ImportLedger(t.Context(), source)
			if err != nil || !imported || count != tc.entries {
				t.Fatal(count, imported, err)
			}
			want := tc.document
			if want == "" {
				want = emptyLedger
			}
			assertImport(t, db, want, count)
			closeTestStore(t, db)
			db = openTestStore(t, path, true)
			defer closeTestStore(t, db)
			assertImport(t, db, want, count)
			if _, imported, err := db.ImportLedger(
				t.Context(),
				source,
			); err != nil || imported ||
				requests.Load() != 1 {
				t.Fatal("import ran again", imported, err, requests.Load())
			}
		})
	}
}

func assertImport(t *testing.T, db *Store, want string, count int) {
	t.Helper()
	health := db.Health()
	if health.Result() != "ok" || health.ImportedEntries == nil ||
		*health.ImportedEntries != count {
		t.Fatal(health)
	}
	data, err := db.LedgerSnapshot(t.Context())
	if err != nil || string(data) != want {
		t.Fatal("stored ledger differs from import", err)
	}
}

func TestInterruptedImportRollsBackBothLedgerAndMarker(t *testing.T) {
	path := filepath.Join(t.TempDir(), "argus.db")
	db := openTestStore(t, path, true)
	// Abort after replacing the document but before writing the marker.
	execTestSQL(t, db, `CREATE TRIGGER interrupt_import BEFORE INSERT ON meta
		WHEN NEW.key = 'ledgerImportCount'
		BEGIN SELECT RAISE(ABORT, 'interrupted'); END`,
	)
	data := importedFixture(t, "backrestwatch-v2.json")
	var requests atomic.Int32
	source := configMapFixture(t, data, &requests)
	if _, imported, err := db.ImportLedger(
		t.Context(),
		source,
	); imported ||
		!errors.Is(err, errWrite) {
		t.Fatal(imported, err)
	}
	var document string
	var marked bool
	if err := db.reader.QueryRowContext(t.Context(), `SELECT document,
		EXISTS(SELECT 1 FROM meta WHERE key = ?) FROM ledger WHERE id = 1`,
		importKey,
	).Scan(&document, &marked); err != nil || marked || document != emptyLedger {
		t.Fatal("interrupted import left a partial transaction", marked, err)
	}
	execTestSQL(t, db, `DROP TRIGGER interrupt_import`)
	closeTestStore(t, db)
	db = openTestStore(t, path, true)
	defer closeTestStore(t, db)
	if _, imported, err := db.ImportLedger(
		t.Context(),
		source,
	); err != nil || !imported ||
		requests.Load() != 2 {
		t.Fatal("interrupted import was not retried", imported, err, requests.Load())
	}
	assertImport(t, db, data, 20)
}

func TestVolumeLossSkipsImportAndStartsEmpty(t *testing.T) {
	db := openTestStore(t, filepath.Join(t.TempDir(), "argus.db"), false)
	defer closeTestStore(t, db)
	var requests atomic.Int32
	source := configMapFixture(t, "", &requests)
	if _, imported, err := db.ImportLedger(
		t.Context(),
		source,
	); err != nil || imported ||
		requests.Load() != 0 {
		t.Fatal("volume loss without import config contacted the source", requests.Load(), err)
	}
	data, err := db.LedgerSnapshot(t.Context())
	if err != nil || string(data) != emptyLedger {
		t.Fatal("new volume did not start with an empty ledger", err)
	}
}

func TestLedgerConditionalSaves(t *testing.T) {
	db := openTestStore(t, filepath.Join(t.TempDir(), "argus.db"), false)
	defer closeTestStore(t, db)
	ctx := t.Context()
	first, second := state.New(db), state.New(db)
	if err := first.Save(ctx, nil); !errors.Is(err, state.ErrNotLoaded) {
		t.Fatal(err)
	}
	for _, ledger := range []*state.Store{first, second} {
		if got, err := ledger.Load(ctx); err != nil || len(got) != 0 {
			t.Fatal(got, err)
		}
	}
	want, err := state.Decode([]byte(importedFixture(t, "backrestwatch-v2.json")))
	if err != nil {
		t.Fatal(err)
	}
	if err := first.Save(ctx, want); err != nil {
		t.Fatal(err)
	}
	if err := first.Save(ctx, want); err != nil {
		t.Fatal("consecutive saves did not chain", err)
	}
	if err := second.Save(ctx, nil); !errors.Is(err, errConflict) {
		t.Fatal("stale writer was accepted", err)
	}
	if err := second.Save(ctx, nil); !errors.Is(err, state.ErrNotLoaded) {
		t.Fatal("conflict did not require reload", err)
	}
	if got, err := second.Load(ctx); err != nil || !state.Equal(got, want) {
		t.Fatal("stored ledger changed", err)
	}
}

func TestLedgerRejectsInvalidDocuments(t *testing.T) {
	db := openTestStore(t, filepath.Join(t.TempDir(), "argus.db"), false)
	defer closeTestStore(t, db)
	ctx := t.Context()
	ledger := state.New(db)
	_, _, version, err := db.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []string{`{"version":3,"entries":{}}`, emptyLedger + strings.Repeat(" ", state.MaxBytes)} {
		if _, err := db.Write(ctx, invalid, version); !errors.Is(err, state.ErrInvalid) {
			t.Fatal("invalid ledger was accepted", err)
		}
	}
	execTestSQL(t, db, `UPDATE ledger SET document = '{}' WHERE id = 1`)
	if _, err := ledger.Load(ctx); !errors.Is(err, state.ErrInvalid) {
		t.Fatal("corrupt ledger was accepted", err)
	}
	if err := ledger.Save(ctx, nil); !errors.Is(err, state.ErrNotLoaded) {
		t.Fatal("corrupt ledger was overwritten", err)
	}
}
