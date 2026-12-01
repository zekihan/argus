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

const (
	importTimeout    = 30 * time.Second
	importRetry      = 10 * time.Second
	importRetryLimit = 5 * time.Minute
)

func openStore(
	ctx context.Context,
	cfg config.Store,
	client *kube.Client,
	logger *slog.Logger,
	reg *metrics.Registry,
) (*store.Store, error) {
	openCtx, cancel := context.WithTimeout(ctx, importTimeout)
	defer cancel()
	from := cfg.ImportLedgerFrom
	db, err := store.Open(openCtx, cfg.Path, from != nil, reg)
	if err != nil {
		return nil, err
	}
	if from != nil {
		importLedger(openCtx, db, ledgerSource(client, from), logger)
	}
	return db, nil
}

func ledgerSource(client *kube.Client, from *config.NamespacedName) *state.ConfigMap {
	return &state.ConfigMap{Client: client, Namespace: from.Namespace, Name: from.Name}
}

func importLedger(
	ctx context.Context,
	db *store.Store,
	source state.Backend,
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

// retryImport repeats a failed startup import with backoff, so a transient API
// error doesn't keep pgBackRest gated until the pod is restarted by hand.
func retryImport(
	ctx context.Context,
	db *store.Store,
	source state.Backend,
	logger *slog.Logger,
	delay time.Duration,
) {
	for !db.LedgerImported() {
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		attemptCtx, cancel := context.WithTimeout(ctx, importTimeout)
		importLedger(attemptCtx, db, source, logger)
		cancel()
		delay = min(delay*2, importRetryLimit)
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
	client *kube.Client,
	logger *slog.Logger,
	reg *metrics.Registry,
) func(context.Context) {
	if db == nil {
		return r.Run
	}
	return func(ctx context.Context) {
		var wg sync.WaitGroup
		wg.Go(func() { db.Maintain(ctx, cfg.RetentionDays, reg) })
		if cfg.ImportLedgerFrom != nil {
			source := ledgerSource(client, cfg.ImportLedgerFrom)
			wg.Go(func() { retryImport(ctx, db, source, logger, importRetry) })
		}
		r.Run(ctx)
		wg.Wait()
	}
}
