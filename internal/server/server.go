// Package server serves the versioned HTTP/JSON API: bearer authentication on
// every route except /healthz, and native TLS that follows certificate renewals.
package server

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/zekihan/go-commons/metrics"

	"github.com/zekihan/argus/internal/config"
	"github.com/zekihan/argus/internal/runner"
	"github.com/zekihan/argus/internal/status"
)

// healthzPath is the unauthenticated health route.
const (
	healthzPath = "/healthz"
	ledgerPath  = "/v1/store/ledger"
	reasonKey   = "reason"
)

type ledgerRoute interface {
	LedgerSnapshot(ctx context.Context) (json.RawMessage, bool, error)
}

// Routes is what the handler serves.
type Routes interface {
	Lookup(path string, now time.Time) (int, any)
	Index(now time.Time) (int, runner.Index)
}

func write(w http.ResponseWriter, r *http.Request, code int, payload any) int {
	body, err := json.Marshal(payload)
	if err != nil {
		code = http.StatusServiceUnavailable
		body = []byte(`{"reason":"response_encoding_error"}`)
	}
	w.WriteHeader(code)
	if r.Method != http.MethodHead {
		if _, err := w.Write(append(body, '\n')); err != nil {
			return code
		}
	}
	return code
}

// Handler serves the versioned HTTP/JSON API.
func Handler(
	routes Routes, tokens []config.AccessToken, source *status.Source, reg *metrics.Registry,
) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		consumer, code := "unauthenticated", http.StatusOK
		if r.URL.Path != healthzPath {
			consumer, code = authorize(r, tokens)
		}
		var payload any
		switch {
		case code != http.StatusOK:
			if code == http.StatusUnauthorized {
				w.Header().Set("WWW-Authenticate", `Bearer realm="argus"`)
			}
			payload = map[string]string{reasonKey: "access denied"}
		case r.URL.Path == ledgerPath && consumer != config.OperatorConsumer:
			code, payload = http.StatusForbidden, map[string]string{reasonKey: "access denied"}
		case r.Method != http.MethodGet && r.Method != http.MethodHead:
			w.Header().Set("Allow", "GET, HEAD")
			code, payload = http.StatusMethodNotAllowed, map[string]string{
				reasonKey: "method not allowed",
			}
		default:
			code, payload = lookup(r, routes, source, start)
		}
		code = write(w, r, code, payload)
		if reg != nil {
			recordRequest(reg, r, consumer, code, time.Since(start))
		}
	})
}

func lookup(r *http.Request, routes Routes, source *status.Source, now time.Time) (int, any) {
	switch path := r.URL.Path; {
	case path == healthzPath:
		return http.StatusOK, map[string]bool{"healthy": true}
	case path == "/v1/checks":
		return routes.Index(now)
	case path == ledgerPath:
		return ledger(r, routes)
	case source != nil && path == "/v1/summary":
		return http.StatusOK, source.Snapshot(r.Context(), now).Summary
	case source != nil && path == "/v1/incidents":
		return incidents(r, source, now)
	case source != nil && strings.HasPrefix(path, "/v1/history/"):
		return history(r, source, now)
	case strings.HasPrefix(path, "/v1/") && len(path) > len("/v1/") && !strings.HasSuffix(path, "/"):
		return routes.Lookup(strings.TrimPrefix(path, "/v1/"), now)
	default:
		return http.StatusNotFound, map[string]string{reasonKey: "unknown route"}
	}
}

func recordRequest(
	reg *metrics.Registry,
	r *http.Request,
	consumer string,
	code int,
	elapsed time.Duration,
) {
	method := r.Method
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch,
		http.MethodDelete, http.MethodConnect, http.MethodOptions, http.MethodTrace:
	default:
		method = "other"
	}
	labels := metrics.Labels{
		"method":   method,
		"route":    apiRoute(r.URL.Path),
		"status":   strconv.Itoa(code),
		"consumer": consumer,
	}
	reg.Counter("http_requests_total", labels).Inc()
	reg.Histogram("http_request_duration_seconds", labels).Observe(elapsed.Seconds())
}

func ledger(r *http.Request, routes Routes) (int, any) {
	if source, ok := routes.(ledgerRoute); ok {
		payload, present, err := source.LedgerSnapshot(r.Context())
		if present {
			if err != nil {
				return http.StatusServiceUnavailable, map[string]string{
					reasonKey: "ledger_unavailable",
				}
			}
			return http.StatusOK, payload
		}
	}
	return http.StatusNotFound, map[string]string{reasonKey: "unknown route"}
}

// apiRoute names the route family of a request for metrics: exact routes by
// name, collection and item paths as one family, everything else unknown.
// Raw paths never become label values.
func apiRoute(path string) string {
	switch {
	case path == healthzPath:
		return healthzPath
	case path == "/v1/checks", path == ledgerPath, path == "/v1/summary", path == "/v1/incidents":
		return path
	case strings.HasPrefix(path, "/v1/history/"):
		return "/v1/history"
	case strings.HasPrefix(path, "/v1/"):
		return "/v1/collection"
	default:
		return "unknown"
	}
}
