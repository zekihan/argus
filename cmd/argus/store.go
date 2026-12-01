package main

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/zekihan/go-commons/metrics"

	"github.com/zekihan/argus/internal/config"
	"github.com/zekihan/argus/internal/kube"
	"github.com/zekihan/argus/internal/runner"
	"github.com/zekihan/argus/internal/state"
	"github.com/zekihan/argus/internal/store"
)

func openStore(
	ctx context.Context,
	cfg config.Store,
	client *kube.Client,
	logger *slog.Logger,
	reg *metrics.Registry,
) (*store.Store, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	from := cfg.ImportLedgerFrom
	db, err := store.Open(ctx, cfg.Path, from != nil, reg)
	if err != nil {
		return nil, err
	}
	if from != nil {
		importLedger(ctx, db, &state.ConfigMap{
			Client: client, Namespace: from.Namespace, Name: from.Name,
		}, logger)
	}
	return db, nil
}

func importLedger(
	ctx context.Context,
	db *store.Store,
	source *state.ConfigMap,
	logger *slog.Logger,
) {
	count, imported, err := db.ImportLedger(ctx, source)
	switch {
	case err != nil:
		logger.ErrorContext(ctx, "Store ledger import failed",
			slog.String("code", db.Health().Result()),
		)
	case imported:
		logger.InfoContext(ctx, "Store ledger imported", slog.Int("entries", count))
	}
}

func closeStore(ctx context.Context, db *store.Store) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return db.Close(ctx)
}

func poll(
	r *runner.Runner,
	cfg *config.Store,
	db *store.Store,
	reg *metrics.Registry,
) func(context.Context) {
	if db == nil {
		return r.Run
	}
	return func(ctx context.Context) {
		var wg sync.WaitGroup
		wg.Go(func() { db.Maintain(ctx, cfg.RetentionDays, reg) })
		r.Run(ctx)
		wg.Wait()
	}
}
