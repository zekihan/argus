package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zekihan/argus/internal/checks/pgbackrest"
	"github.com/zekihan/argus/internal/config"
	"github.com/zekihan/argus/internal/kube"
	"github.com/zekihan/argus/internal/state"
)

func TestStoreStartupImportsAndReportsCount(t *testing.T) {
	ledger, err := os.ReadFile("../../internal/state/testdata/backrestwatch-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Path != "/api/v1/namespaces/argus/configmaps/argus-state" ||
			r.Method != http.MethodGet {
			t.Error(r.Method, r.URL.Path)
		}
		if err := json.NewEncoder(w).Encode(map[string]any{
			"metadata": map[string]string{"resourceVersion": "1"},
			"data":     map[string]string{state.Key: string(ledger)},
		}); err != nil {
			t.Error(err)
		}
	}))
	defer srv.Close()
	dir := t.TempDir()
	cfg := config.Default()
	cfg.Store = &config.Store{
		Path: filepath.Join(
			dir,
			"argus.db",
		),
		ImportLedgerFrom: &config.NamespacedName{Namespace: "argus", Name: "argus-state"},
	}
	client, err := kube.New(srv.URL, "", "", "test", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	db, err := openStore(t.Context(), *cfg.Store, client, logger, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := closeStore(t.Context(), db); err != nil {
			t.Error(err)
		}
	}()
	r, err := buildRunner(cfg, nil, logger, nil, db)
	if err != nil {
		t.Fatal(err)
	}
	_, index := r.Index(time.Now())
	body, err := json.Marshal(index)
	if err != nil || index.Results["store"] != "ok" ||
		!bytes.Contains(body, []byte(`"importedEntries":1`)) ||
		!strings.Contains(logs.String(), `"entries":1`) ||
		requests.Load() != 1 {
		t.Fatal(string(body), err, logs.String(), requests.Load())
	}
}

func TestOnceReadsLedgerSnapshotWithoutConfigMapOrStoreWrites(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ledger.json")
	dbPath := filepath.Join(dir, "argus.db")
	configPath := filepath.Join(dir, "config.json")
	now := time.Now().UTC()
	cluster, ledger := onceFixture(t, now)
	configuration := fmt.Appendf(nil, `{"store":{"path":%q},
		"checks":{"pgbackrest":{"clusters":[{"namespace":"db","name":"db","repos":{"repo1":{}}}]}}}`, dbPath)
	for file, data := range map[string][]byte{path: ledger, configPath: configuration} {
		if err := os.WriteFile(file, data, 0o400); err != nil {
			t.Fatal(err)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || strings.Contains(r.URL.Path, "configmaps") {
			t.Error("unexpected state request", r.Method, r.URL.Path)
		}
		clusters := []kube.Cluster{}
		if strings.HasSuffix(r.URL.Path, "/postgresclusters") {
			clusters = append(clusters, cluster)
		}
		if err := json.NewEncoder(w).Encode(map[string]any{
			"metadata": map[string]string{"resourceVersion": "1"}, "items": clusters,
		}); err != nil {
			t.Error(err)
		}
	}))
	defer srv.Close()
	var stdout bytes.Buffer
	err := run([]string{
		"once", "-check", "pgbackrest", "-config", configPath,
		"-api-url", srv.URL, "-state", path,
	}, &stdout, slog.New(slog.DiscardHandler))
	if err != nil || !strings.Contains(stdout.String(), `"healthy": true`) {
		t.Fatal(err, stdout.String())
	}
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, ledger) {
		t.Fatal("once modified the snapshot", err)
	}
	if _, err := os.Stat(dbPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("once opened the configured database", err)
	}
}

func onceFixture(t *testing.T, now time.Time) (kube.Cluster, []byte) {
	t.Helper()
	created, completed := now.Add(-24*time.Hour), now.Add(-time.Hour)
	raw := fmt.Appendf(
		nil,
		`{"metadata":{"namespace":"db","name":"db","uid":"uid","creationTimestamp":%q},
		"spec":{"backups":{"pgbackrest":{"repos":[{"name":"repo1"}]}}},
		"status":{"pgbackrest":{"repos":[{"name":"repo1","stanzaCreated":true}],
		"scheduledBackups":[{"repo":"repo1","succeeded":1,"completionTime":%q}]}}}`,
		created.Format(time.RFC3339),
		completed.Format(time.RFC3339),
	)
	var cluster kube.Cluster
	if err := json.Unmarshal(raw, &cluster); err != nil {
		t.Fatal(err)
	}
	cfg := config.PGBackRest{
		MaxAgeSeconds: 28800,
		Clusters: []config.Cluster{
			{Namespace: "db", Name: "db", Repos: map[string]config.Repository{"repo1": {}}},
		},
	}
	_, entries, err := pgbackrest.Evaluate(
		cfg,
		pgbackrest.Sample{Clusters: []kube.Cluster{cluster}},
		nil,
		now,
	)
	if err != nil || len(entries) != 1 {
		t.Fatal(entries, err)
	}
	data, err := state.Encode(entries)
	if err != nil {
		t.Fatal(err)
	}
	cluster.Status.PGBackRest.ScheduledBackups = nil
	return cluster, data
}

func TestStoreImportRetriesAfterTransientFailure(t *testing.T) {
	ledger, err := os.ReadFile("../../internal/state/testdata/backrestwatch-v2.json")
	if err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// The client makes three attempts per read; fail the whole startup import.
		if requests.Add(1) <= 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if err := json.NewEncoder(w).Encode(map[string]any{
			"metadata": map[string]string{"resourceVersion": "1"},
			"data":     map[string]string{state.Key: string(ledger)},
		}); err != nil {
			t.Error(err)
		}
	}))
	defer srv.Close()
	cfg := config.Store{
		Path:             filepath.Join(t.TempDir(), "argus.db"),
		ImportLedgerFrom: &config.NamespacedName{Namespace: "argus", Name: "argus-state"},
	}
	client, err := kube.New(srv.URL, "", "", "test", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.DiscardHandler)
	db, err := openStore(t.Context(), cfg, client, logger, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := closeStore(t.Context(), db); err != nil {
			t.Error(err)
		}
	}()
	if db.LedgerImported() {
		t.Fatal("the failed startup import was reported as committed")
	}
	retryImport(t.Context(), db, ledgerSource(client, cfg.ImportLedgerFrom), logger,
		time.Millisecond)
	if !db.LedgerImported() || requests.Load() != 4 {
		t.Fatal(db.Health(), requests.Load())
	}
}
