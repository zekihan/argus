package runner

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zekihan/go-commons/metrics"

	"github.com/zekihan/argus/internal/result"
)

func scrapeRegistry(t *testing.T, reg *metrics.Registry) string {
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

func TestCollectionHealthGaugeFollowsSamples(t *testing.T) {
	check := &fakeCheck{collections: healthyCollections()}
	r, _ := newRunner(check, nil)
	reg := metrics.New()
	r.SetMetrics(reg)

	r.Refresh(t.Context(), "fake")
	body := scrapeRegistry(t, reg)
	for _, want := range []string{
		`argus_collection_healthy{collection="things"} 1`,
		`argus_collection_healthy{collection="things/system"} 1`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("metrics missing %q:\n%s", want, body)
		}
	}

	check.mu.Lock()
	check.err = errors.New("collection failed")
	check.mu.Unlock()
	r.Refresh(t.Context(), "fake")
	body = scrapeRegistry(t, reg)
	for _, want := range []string{
		`argus_collection_healthy{collection="things"} 0`,
		`argus_collection_healthy{collection="things/system"} 0`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("metrics missing %q after failure:\n%s", want, body)
		}
	}
}

func TestCollectionHealthGaugeDisabledWithoutRegistry(t *testing.T) {
	check := &fakeCheck{collections: healthyCollections()}
	r, _ := newRunner(check, nil)
	// No SetMetrics: samples must publish without metrics.
	r.Refresh(t.Context(), "fake")
}

func TestCollectionHealthExpiresBetweenSamples(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		collections := healthyCollections()
		expires := time.Now().Add(time.Minute)
		collections[0].Items[0].Refine = func(now time.Time, item *result.Item) {
			if now.After(expires) {
				item.Results["ready"] = "stale"
			}
		}
		r, _ := newRunner(&fakeCheck{collections: collections}, nil)
		reg := metrics.New()
		r.SetMetrics(reg)
		r.AddScheduled("probes/group", []ScheduledItem{{Name: "one", MaxAge: 3 * time.Minute}})
		r.Refresh(t.Context(), "fake")
		item := result.Item{Target: "one", Results: map[string]string{"ready": result.OK}}
		r.PublishScheduled(t.Context(), "probes/group", item, time.Now(), time.Now())
		handler := r.MetricsHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			reg.WritePrometheus(w)
		}))
		scrape := func(things, system, scheduled string) {
			t.Helper()
			resp := httptest.NewRecorder()
			handler.ServeHTTP(
				resp,
				httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", nil),
			)
			for route, want := range map[string]string{
				"things": things, "things/system": system, "probes/group": scheduled,
			} {
				series := collectionHealthy + `{collection="` + route + `"} ` + want + "\n"
				if !strings.Contains(resp.Body.String(), series) {
					t.Errorf("missing %q in %s", series, resp.Body.String())
				}
			}
		}
		scrape("1", "1", "1")
		<-time.After(3 * time.Minute)
		scrape("0", "1", "1")
		<-time.After(time.Second)
		scrape("0", "0", "0")
		if code, _ := r.Lookup("things/system", time.Now()); code != http.StatusServiceUnavailable {
			t.Fatal("expected a stale collection")
		}
		r.Refresh(t.Context(), "fake")
		r.PublishScheduled(t.Context(), "probes/group", item, time.Now(), time.Now())
		scrape("0", "1", "1")
	})
}
