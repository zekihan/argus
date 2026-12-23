// Command argus serves read-only health checks, runs one check from the
// command line, or validates a ledger before import.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/zekihan/go-commons/metrics"

	"github.com/zekihan/argus/internal/checks"
	"github.com/zekihan/argus/internal/config"
	"github.com/zekihan/argus/internal/journey"
	"github.com/zekihan/argus/internal/kube"
	"github.com/zekihan/argus/internal/result"
	"github.com/zekihan/argus/internal/runner"
	"github.com/zekihan/argus/internal/server"
	"github.com/zekihan/argus/internal/state"
	"github.com/zekihan/argus/internal/status"
	"github.com/zekihan/argus/internal/store"
	"github.com/zekihan/argus/internal/ui"
	"github.com/zekihan/argus/internal/verifylog"
)

var version = "dev"

const usage = `Usage:
  argus journeys
  argus serve -config FILE [-check-config]
  argus once -check NAME [-config FILE] [-api-url URL] [-snapshot FILE] [-state FILE]
  argus state validate -file FILE
  argus pgbackrest-verify -log FILE
  argus -version`

// errUnhealthy makes once exit 1 without an error message.
var errUnhealthy = errors.New("unhealthy")

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	code := 0
	if err := run(os.Args[1:], os.Stdout, logger); err != nil {
		switch {
		case errors.Is(err, errUnhealthy):
			code = 1
		case errors.Is(err, flag.ErrHelp):
			code = 2
		default:
			logger.Error("Argus stopped", slog.String("error", err.Error()))
			code = 2
		}
	}
	os.Exit(code)
}

func run(args []string, stdout io.Writer, logger *slog.Logger) error {
	if len(args) == 1 && (args[0] == "-version" || args[0] == "--version" || args[0] == "version") {
		_, err := fmt.Fprintln(stdout, version)
		return err
	}
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, usage)
		return flag.ErrHelp
	}
	switch args[0] {
	case "journeys":
		if len(args) != 1 {
			return flag.ErrHelp
		}
		return journey.Serve()
	case "serve":
		return serve(args[1:], stdout, logger)
	case "once":
		return once(args[1:], stdout, logger)
	case "state":
		if len(args) < 2 || args[1] != "validate" {
			fmt.Fprintln(os.Stderr, usage)
			return flag.ErrHelp
		}
		return validateState(args[2:], stdout)
	case "pgbackrest-verify":
		return pgbackrestVerify(args[1:], stdout)
	default:
		fmt.Fprintln(os.Stderr, usage)
		return flag.ErrHelp
	}
}

func parseCommandFlags(fs *flag.FlagSet, args []string) error {
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("%s does not take positional arguments", fs.Name())
	}
	return nil
}

type apiFlags struct {
	url, tokenFile, caFile *string
}

func addAPIFlags(fs *flag.FlagSet) apiFlags {
	return apiFlags{
		url: fs.String(
			"api-url",
			"",
			"Kubernetes HTTPS origin, or a loopback kubectl proxy such as http://127.0.0.1:8001; defaults to the in-cluster environment",
		),
		tokenFile: fs.String(
			"token-file",
			"/var/run/secrets/kubernetes.io/serviceaccount/token",
			"Projected service-account token",
		),
		caFile: fs.String(
			"ca-file",
			"/var/run/secrets/kubernetes.io/serviceaccount/ca.crt",
			"Kubernetes CA bundle",
		),
	}
}

func (f apiFlags) client(timeout time.Duration) (*kube.Client, error) {
	origin := *f.url
	if origin == "" {
		host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
		if host == "" || port == "" {
			return nil, errors.New("set -api-url or the in-cluster Kubernetes service environment")
		}
		origin = "https://" + net.JoinHostPort(host, port)
	}
	return kube.New(origin, *f.tokenFile, *f.caFile, version, timeout)
}

// buildRunner assembles the check runner with its metrics and prober.
func buildRunner(
	cfg config.Config,
	client *kube.Client,
	logger *slog.Logger,
	reg *metrics.Registry,
	db *store.Store,
) (*runner.Runner, error) {
	var health runner.HealthSource
	if client != nil {
		health = client
	}
	deps := checks.Deps{API: client, Logger: logger, Metrics: reg}
	if db != nil {
		deps.Ledger = state.New(db)
		deps.Store = db
	}
	built, err := checks.Build(cfg, deps)
	if err != nil {
		return nil, err
	}
	r := runner.New(logger, version, health, time.Duration(cfg.MaxSampleAgeSeconds)*time.Second)
	if reg != nil {
		r.SetMetrics(reg)
	}
	r.SetStore(db)
	if client != nil {
		r.ProbeEvery(
			client,
			time.Duration(cfg.PollIntervalSeconds)*time.Second,
			time.Duration(cfg.RequestTimeoutSeconds)*time.Second,
		)
	}
	for _, b := range built {
		r.Add(b.Check, b.Timing)
	}
	return r, nil
}

// listenOn binds the main listener.
func listenOn(ctx context.Context, addr string) (net.Listener, error) {
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("cannot listen on %s", addr)
	}
	return listener, nil
}

// metricsListenerFor creates the internal metrics listener, if enabled.
func metricsListenerFor(
	ctx context.Context,
	cfg config.Config,
	reg *metrics.Registry,
) (net.Listener, *http.Server, error) {
	if reg == nil {
		return nil, nil, nil
	}
	listener, err := (&net.ListenConfig{}).Listen(
		ctx,
		"tcp",
		cfg.MetricsAddress,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("cannot listen on metrics %s", cfg.MetricsAddress)
	}
	return listener, reg.Server(cfg.MetricsAddress), nil
}

// serveMetrics serves the internal metrics endpoint until shutdown.
func serveMetrics(srv *http.Server, listener net.Listener, logger *slog.Logger) {
	if serr := srv.Serve(listener); serr != nil &&
		!errors.Is(serr, http.ErrServerClosed) {
		logger.Error("Metrics server failed")
	}
}

func serve(args []string, stdout io.Writer, logger *slog.Logger) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	configFile := fs.String("config", "/config/config.json", "Strict JSON configuration file")
	checkConfig := fs.Bool(
		"check-config",
		false,
		"Validate configuration and exit without contacting Kubernetes",
	)
	api := addAPIFlags(fs)
	if err := parseCommandFlags(fs, args); err != nil {
		return err
	}
	cfg, err := config.Load(*configFile)
	if err != nil {
		return err
	}
	if *checkConfig {
		_, err := fmt.Fprintln(stdout, "Configuration is valid")
		return err
	}
	var client *kube.Client
	if checks.Kubernetes(cfg) || requiresAlertAPI(cfg) ||
		(cfg.Store != nil && cfg.Store.ImportLedgerFrom != nil) {
		if client, err = api.client(
			time.Duration(cfg.RequestTimeoutSeconds) * time.Second,
		); err != nil {
			return err
		}
		defer client.HTTP.CloseIdleConnections()
	}
	var reg *metrics.Registry
	if cfg.MetricsAddress != "" {
		reg = metrics.New()
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return serveConfigured(ctx, cfg, client, logger, reg)
}

func serveConfigured(
	ctx context.Context,
	cfg config.Config,
	client *kube.Client,
	logger *slog.Logger,
	reg *metrics.Registry,
) (err error) {
	var db *store.Store
	if cfg.Store != nil {
		db, err = openStore(ctx, *cfg.Store, client, logger, reg)
		if err != nil {
			return err
		}
		defer func() { err = errors.Join(err, closeStore(ctx, db)) }()
	}
	r, err := buildRunner(cfg, client, logger, reg, db)
	if err != nil {
		return err
	}
	alerts, err := buildAlerting(ctx, cfg, r, db, client != nil, logger, reg)
	if err != nil {
		return err
	}
	var certificates *server.Reloader
	if cfg.TLS != nil {
		if certificates, err = server.NewReloader(
			cfg.TLS.CertFile,
			cfg.TLS.KeyFile,
			30*time.Second,
			logger,
		); err != nil {
			return err
		}
	}
	listener, err := listenOn(ctx, cfg.ListenAddress)
	if err != nil {
		return err
	}
	defer func() { _ = listener.Close() }()
	source := status.New(alerts.engine, db)
	extra, err := bindStatusListeners(ctx, cfg, source, alerts)
	if err != nil {
		return err
	}
	defer closeEndpoints(extra)
	endpoints := make([]server.Endpoint, 0, 1+len(extra))
	endpoints = append(endpoints, server.Endpoint{
		Listener: listener, Handler: server.Handler(r, cfg.APITokens(), source, reg),
		Certificates: certificates,
	})
	endpoints = append(endpoints, extra...)
	// Metrics ride a separate internal listener that is never routed through
	// the public ingress. An empty metricsAddress disables them.
	metricsListener, metricsSrv, err := metricsListenerFor(ctx, cfg, reg)
	if err != nil {
		return err
	}
	if metricsSrv != nil {
		metricsSrv.Handler = alerts.metricsHandler(r.MetricsHandler(metricsSrv.Handler))
		go serveMetrics(metricsSrv, metricsListener, logger)
	}
	enabled := cfg.Enabled()
	names := make([]string, 0, len(enabled))
	for _, e := range enabled {
		names = append(names, e.Name)
	}
	logger.InfoContext(
		ctx,
		"Starting argus",
		slog.String("version", version),
		slog.Any("checks", names),
		slog.String("address", cfg.ListenAddress),
		slog.String("metrics", cfg.MetricsAddress),
		slog.Bool("tls", cfg.TLS != nil),
	)
	runChecks := poll(r, cfg.Store, db, client, logger, reg)
	err = server.Serve(
		ctx,
		func(ctx context.Context) { alerts.run(ctx, runChecks) },
		logger,
		endpoints...,
	)
	return drainMetrics(ctx, metricsSrv, err)
}

func bindStatusListeners(
	ctx context.Context, cfg config.Config, source *status.Source, alerts *alertRuntime,
) ([]server.Endpoint, error) {
	var endpoints []server.Endpoint
	for _, route := range []struct {
		name, address string
		handler       http.Handler
	}{
		{"ui", cfg.UIAddress, ui.Handler{Source: source}},
		{"public", cfg.PublicAddress, ui.Watchdog(alerts.Watchdog)},
	} {
		if route.address == "" {
			continue
		}
		listener, err := listenOn(ctx, route.address)
		if err != nil {
			closeEndpoints(endpoints)
			return nil, fmt.Errorf("cannot bind %s listener", route.name)
		}
		endpoints = append(endpoints, server.Endpoint{Listener: listener, Handler: route.handler})
	}
	return endpoints, nil
}

func closeEndpoints(endpoints []server.Endpoint) {
	for _, endpoint := range endpoints {
		_ = endpoint.Listener.Close()
	}
}

// drainMetrics gracefully shuts down the metrics listener and joins errors.
func drainMetrics(ctx context.Context, metricsSrv *http.Server, err error) error {
	if metricsSrv == nil {
		return err
	}
	drainCtx, drainCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer drainCancel()
	if shutdownErr := metricsSrv.Shutdown(drainCtx); shutdownErr != nil {
		err = errors.Join(err, shutdownErr)
	}
	return err
}

func once(args []string, stdout io.Writer, logger *slog.Logger) error {
	fs := flag.NewFlagSet("once", flag.ContinueOnError)
	configFile := fs.String("config", "/config/config.json", "Strict JSON configuration file")
	name := fs.String("check", "", "Check to run: a configured check name, or pki-lifecycle")
	snapshot := fs.String(
		"snapshot",
		"",
		"pki-lifecycle only: offline CertificateList JSON (kubectl get certificates -A -o json)",
	)
	stateFile := fs.String("state", "", "Read-only pgBackRest ledger snapshot")
	api := addAPIFlags(fs)
	if err := parseCommandFlags(fs, args); err != nil {
		return err
	}
	if *name == "" {
		return errors.New("once requires -check")
	}
	if *stateFile != "" && *name != "pgbackrest" {
		return errors.New("-state applies only to pgbackrest")
	}
	if *name == "pki-lifecycle" {
		return pkiLifecycle(*snapshot, api, stdout)
	}
	if *snapshot != "" {
		return errors.New("-snapshot applies only to pki-lifecycle")
	}
	return onceConfigured(*configFile, *name, *stateFile, api, stdout, logger)
}

func onceConfigured(
	configFile, name, stateFile string,
	api apiFlags,
	stdout io.Writer,
	logger *slog.Logger,
) error {
	cfg, err := config.Load(configFile)
	if err != nil {
		return err
	}
	cfg.Checks = onlyCheck(cfg.Checks, name)
	if len(cfg.Enabled()) == 0 {
		return fmt.Errorf("check %s is not enabled in the configuration", name)
	}
	var client *kube.Client
	if checks.Kubernetes(cfg) {
		if client, err = api.client(
			time.Duration(cfg.RequestTimeoutSeconds) * time.Second,
		); err != nil {
			return err
		}
		defer client.HTTP.CloseIdleConnections()
	}
	quiet := slog.New(slog.DiscardHandler)
	deps := checks.Deps{API: client, Logger: logger, ReadOnly: true}
	if stateFile != "" {
		ledger, err := state.OpenSnapshot(stateFile)
		if err != nil {
			return err
		}
		deps.Ledger = ledger
	} else if name == "pgbackrest" && cfg.Store != nil {
		return errors.New("once -check pgbackrest requires -state when store is configured")
	}
	built, err := checks.Build(cfg, deps)
	if err != nil {
		return err
	}
	r := runner.New(quiet, version, nil, 0)
	r.Add(built[0].Check, built[0].Timing)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	r.Refresh(ctx, name)
	healthy, output := checkOutput(r.Envelopes(name, time.Now()), name)
	if err := printJSON(stdout, output); err != nil {
		return err
	}
	if !healthy {
		return errUnhealthy
	}
	return nil
}

// checkOutput reports whether every envelope is healthy and folds a
// multi-envelope result into one document.
func checkOutput(envelopes []result.Envelope, name string) (bool, any) {
	healthy := true
	for _, e := range envelopes {
		healthy = healthy && e.Healthy
	}
	if len(envelopes) == 1 {
		return healthy, envelopes[0]
	}
	return healthy, struct {
		Check       string            `json:"check"`
		Healthy     bool              `json:"healthy"`
		Collections []result.Envelope `json:"collections"`
	}{name, healthy, envelopes}
}

//nolint:gocyclo // Each case selects one configured check.
func onlyCheck(all config.Checks, name string) config.Checks {
	var only config.Checks
	switch name {
	case "hosts":
		only.Hosts = all.Hosts
	case "pvcs":
		only.PVCs = all.PVCs
	case "doh":
		only.DoH = all.DoH
	case "nodes":
		only.Nodes = all.Nodes
	case "postgres":
		only.Postgres = all.Postgres
	case "pgbackrest":
		only.PGBackRest = all.PGBackRest
	case "longhorn":
		only.Longhorn = all.Longhorn
	case "cronjobs":
		only.CronJobs = all.CronJobs
	case "certificates":
		only.Certificates = all.Certificates
	case "pki":
		only.PKI = all.PKI
	case "externalsecrets":
		only.ExternalSecrets = all.ExternalSecrets
	case "argocd":
		only.ArgoCD = all.ArgoCD
	case "pbs":
		only.PBS = all.PBS
	case "upstreams":
		only.Upstreams = all.Upstreams
	case "ct":
		only.CT = all.CT
	case "truenas":
		only.TrueNAS = all.TrueNAS
	}
	return only
}

func printJSON(stdout io.Writer, value any) error {
	encoder := json.NewEncoder(stdout)
	encoder.SetIndent("", "  ")
	return encoder.Encode(value)
}

func validateState(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("state validate", flag.ContinueOnError)
	file := fs.String(
		"file",
		"",
		"Exported ledger (backrestwatch evidence.json) to validate before import",
	)
	if err := parseCommandFlags(fs, args); err != nil {
		return err
	}
	if *file == "" {
		return errors.New("state validate requires -file")
	}
	ledger, err := state.ValidateFile(*file)
	if err != nil {
		return err
	}
	data, err := state.Encode(ledger)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(
		stdout,
		"Ledger is valid: %d entries, %d bytes as a version 2 document (limit %d)\n",
		len(ledger),
		len(data),
		state.MaxBytes,
	)
	return err
}

// pgbackrestVerify judges a `pgbackrest verify --verbose` log file, printing a
// JSON report and exiting 1 unless at least one backup verified without errors.
func pgbackrestVerify(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("pgbackrest-verify", flag.ContinueOnError)
	file := fs.String(
		"log",
		"",
		"Log file of one pgbackrest verify run (--log-level-file=info --verbose)",
	)
	if err := parseCommandFlags(fs, args); err != nil {
		return err
	}
	if *file == "" {
		return errors.New("pgbackrest-verify requires -log")
	}
	f, err := os.Open(*file)
	if err != nil {
		return errors.New("pgbackrest-verify cannot open the log")
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, verifylog.MaxBytes+1))
	if err != nil {
		return errors.New("pgbackrest-verify cannot read the log")
	}
	if len(data) > verifylog.MaxBytes {
		return fmt.Errorf("pgbackrest-verify log exceeds %d bytes", verifylog.MaxBytes)
	}
	report := verifylog.Parse(data)
	if err := json.NewEncoder(stdout).Encode(report); err != nil {
		return err
	}
	if !report.Healthy() {
		return errUnhealthy
	}
	return nil
}
