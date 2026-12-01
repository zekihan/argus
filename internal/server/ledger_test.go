package server

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/zekihan/argus/internal/config"
	"github.com/zekihan/argus/internal/runner"
	"github.com/zekihan/argus/internal/state"
	"github.com/zekihan/argus/internal/store"
)

func TestLedgerSnapshotUsesBearerAndReturnsOnlyCommittedDocuments(t *testing.T) {
	db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "argus.db"), false, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := db.Close(t.Context()); err != nil {
			t.Error(err)
		}
	}()
	r := runner.New(slog.New(slog.DiscardHandler), "test", nil, time.Minute)
	token := writeToken(t, testToken)
	handler := Handler(r, testTokens(config.OperatorConsumer, token), nil, nil)
	if got := requestLedger(t, handler, testToken).Code; got != http.StatusNotFound {
		t.Fatal(got)
	}
	r.SetStore(db)
	if got := requestLedger(t, handler, "").Code; got != http.StatusUnauthorized {
		t.Fatal(got)
	}

	now := time.Now().UTC()
	first, second := state.Ledger{}, state.Ledger{}
	for _, item := range []string{"db/db/repo1", "db/db/repo2"} {
		entry := state.Entry{RepositoryID: "a", UID: "uid", Created: now}
		first[item] = entry
		entry.RepositoryID = "b"
		second[item] = entry
	}
	ledger := state.New(db)
	if _, err := ledger.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := ledger.Save(t.Context(), first); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- rotateLedger(t.Context(), ledger, first, second) }()
	for range 50 {
		rec := requestLedger(t, handler, testToken)
		snapshot, err := state.Decode(rec.Body.Bytes())
		if rec.Code != http.StatusOK || err != nil ||
			(!state.Equal(snapshot, first) && !state.Equal(snapshot, second)) {
			t.Error("invalid or partial snapshot", rec.Code, err)
			break
		}
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func rotateLedger(ctx context.Context, ledger *state.Store, first, second state.Ledger) error {
	for range 50 {
		if err := ledger.Save(ctx, second); err != nil {
			return err
		}
		if err := ledger.Save(ctx, first); err != nil {
			return err
		}
	}
	return nil
}

func requestLedger(t *testing.T, handler http.Handler, token string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, ledgerPath, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}
