package server

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"
)

type Endpoint struct {
	Listener     net.Listener
	Handler      http.Handler
	Certificates *Reloader
}

// Serve runs the poller and HTTP listeners, then drains both on cancellation.
func Serve(
	ctx context.Context, run func(context.Context), logger *slog.Logger, endpoints ...Endpoint,
) error {
	return serve(ctx, run, logger, 15*time.Second, endpoints...)
}

func serve(
	ctx context.Context, run func(context.Context), logger *slog.Logger,
	shutdownTimeout time.Duration, endpoints ...Endpoint,
) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	serveDone := make(chan error, len(endpoints))
	servers := make([]*http.Server, 0, len(endpoints))
	for _, endpoint := range endpoints {
		srv := newHTTPServer(endpoint.Handler)
		listener := endpoint.Listener
		if endpoint.Certificates != nil {
			srv.TLSConfig = &tls.Config{
				MinVersion:     tls.VersionTLS12,
				GetCertificate: endpoint.Certificates.GetCertificate,
			}
			listener = tls.NewListener(listener, srv.TLSConfig)
		}
		servers = append(servers, srv)
		go func() { serveDone <- srv.Serve(listener) }()
	}
	pollDone := make(chan struct{})
	go func() { defer close(pollDone); run(ctx) }()
	var err error
	select {
	case <-ctx.Done():
	case serveErr := <-serveDone:
		if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			err = errors.New("HTTP server failed")
		}
	}
	cancel()
	drainCtx, drainCancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer drainCancel()
	err = errors.Join(err, shutdownHTTP(drainCtx, servers))
	select {
	case <-pollDone:
	case <-drainCtx.Done():
		err = errors.Join(err, fmt.Errorf("wait for polling goroutine: %w", drainCtx.Err()))
	}
	if logger != nil {
		logger.InfoContext(ctx, "Server stopped")
	}
	return err
}

func newHTTPServer(handler http.Handler) *http.Server {
	return &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       30 * time.Second,
		MaxHeaderBytes:    16 * 1024,
		// Handshake and HTTP errors can include client data.
		ErrorLog: slog.NewLogLogger(slog.DiscardHandler, slog.LevelError),
	}
}

func shutdownHTTP(ctx context.Context, servers []*http.Server) error {
	var drains sync.WaitGroup
	errs := make(chan error, len(servers))
	for _, srv := range servers {
		drains.Go(func() {
			if err := srv.Shutdown(ctx); err != nil {
				_ = srv.Close()
				errs <- errors.New("HTTP server shutdown timed out")
			}
		})
	}
	drains.Wait()
	close(errs)
	var err error
	for drainErr := range errs {
		err = errors.Join(err, drainErr)
	}
	return err
}
