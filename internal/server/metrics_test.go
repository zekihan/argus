package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/zekihan/go-commons/metrics"

	"github.com/zekihan/argus/internal/config"
)

func scrape(t *testing.T, reg *metrics.Registry) string {
	t.Helper()
	recorder := httptest.NewRecorder()
	reg.Handler().
		ServeHTTP(recorder, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("metrics scrape = %d, want 200", recorder.Code)
	}
	body, err := io.ReadAll(recorder.Result().Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func get(t *testing.T, handler http.Handler, path, token string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)
	return recorder
}

func TestHandlerRecordsRequestsByRouteFamily(t *testing.T) {
	reg := metrics.New()
	handler := Handler(
		fakeRoutes{},
		testTokens(config.DefaultConsumer, writeToken(t, testToken)),
		nil,
		reg,
	)

	if recorder := get(t, handler, "/healthz", ""); recorder.Code != http.StatusOK {
		t.Fatalf("healthz = %d, want 200", recorder.Code)
	}
	if recorder := get(
		t,
		handler,
		"/v1/things/ns/a",
		testToken,
	); recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("collection = %d, want 503", recorder.Code)
	}
	if recorder := get(t, handler, "/v1/checks", testToken); recorder.Code != http.StatusOK {
		t.Fatalf("checks = %d, want 200", recorder.Code)
	}
	if recorder := get(t, handler, "/nope", testToken); recorder.Code != http.StatusNotFound {
		t.Fatalf("unknown = %d, want 404", recorder.Code)
	}

	body := scrape(t, reg)
	for _, want := range []string{
		`http_requests_total{consumer="unauthenticated",method="GET",route="/healthz",status="200"} 1`,
		`http_requests_total{consumer="default",method="GET",route="/v1/checks",status="200"} 1`,
		`http_requests_total{consumer="default",method="GET",route="/v1/collection",status="503"} 1`,
		`http_requests_total{consumer="default",method="GET",route="unknown",status="404"} 1`,
		`http_request_duration_seconds_bucket{consumer="unauthenticated",method="GET",route="/healthz",status="200"`,
		"go_goroutines",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics missing %q:\n%s", want, body)
		}
	}
}

func TestHandlerWithoutRegistryServesUnchanged(t *testing.T) {
	handler := Handler(
		fakeRoutes{},
		testTokens(config.DefaultConsumer, writeToken(t, testToken)),
		nil,
		nil,
	)
	if recorder := get(t, handler, "/healthz", ""); recorder.Code != http.StatusOK {
		t.Fatalf("healthz = %d, want 200", recorder.Code)
	}
}
