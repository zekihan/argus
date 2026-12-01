package probes

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zekihan/go-commons/metrics"

	"github.com/zekihan/argus/internal/config"
	"github.com/zekihan/argus/internal/notify/telegram"
	"github.com/zekihan/argus/internal/probe"
	"github.com/zekihan/argus/internal/result"
	"github.com/zekihan/argus/internal/runner"
	"github.com/zekihan/argus/internal/store"
)

type groupFixture struct {
	Name  string           `json:"name"`
	Items []map[string]any `json:"items"`
}

func loadGroups(
	t *testing.T,
	p config.Probes,
	a config.Alerting,
	groups []groupFixture,
) config.Config {
	t.Helper()
	dir := t.TempDir()
	for _, group := range groups {
		data, err := json.Marshal(group)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "probes-"+group.Name+".json")
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		p.GroupFiles = append(p.GroupFiles, path)
	}
	defaults := config.Default()
	defaults.Probes, defaults.Alerting = &p, &a
	data, err := json.Marshal(defaults)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	return loaded
}

const (
	pipelineGroup = "probes/pipeline"
	deliveryItem  = pipelineGroup + "/delivery"
)

func TestPipelineProbesPublishRoutesAndStoreEveryAttempt(t *testing.T) {
	const fixtureMarker = "credential-shaped-response-text"
	var mu sync.Mutex
	bad := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("User-Agent") != "Argus-test" {
			t.Error("configured User-Agent missing")
		}
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.URL.Query().Get("query") == "up":
			_, _ = io.WriteString(
				w,
				`{"status":"success","data":{"resultType":"vector","result":[{"value":[123,"1"]}]}}`,
			)
		case bad:
			_, _ = io.WriteString(
				w,
				`{"status":"success","data":{"resultType":"vector","result":[{"value":[123,"`+fixtureMarker+`"]}]}}`,
			)
		default:
			_, _ = io.WriteString(
				w,
				`{"status":"success","data":{"resultType":"vector","result":[]}}`,
			)
		}
	}))
	defer server.Close()

	cfg := loadGroups(t, config.Probes{UserAgent: "Argus-test"}, config.Alerting{}, []groupFixture{
		{Name: "pipeline", Items: []map[string]any{
			pipelineItem("up", server.URL+"/api/v1/query?query=up", "data.result[0].value[1]", "1"),
			pipelineItem(
				"delivery",
				server.URL+"/api/v1/query?query=failed",
				"data.result",
				[]any{},
			),
		}},
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "argus.db"), false, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close(context.WithoutCancel(ctx)) }()
	reg := metrics.New()
	r := runner.New(slog.New(slog.DiscardHandler), "", nil, 0)
	r.SetStore(db)
	r.SetMetrics(reg)
	g := Register(cfg.Probes, cfg.Alerting.ResolvedPolicies(), r, reg)

	published := make(chan string, 8)
	scheduler, err := probe.NewScheduler(
		g.Items[:2],
		0,
		nil,
		func(ctx context.Context, sample probe.Sample) {
			g.Publish(ctx, sample)
			published <- sample.ItemID
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if code, _ := r.Lookup(deliveryItem, time.Now()); code != http.StatusServiceUnavailable {
		t.Fatalf("unobserved probe returned %d", code)
	}
	var worker sync.WaitGroup
	worker.Go(func() { _ = scheduler.Run(ctx) })
	defer func() { cancel(); worker.Wait() }()
	scheduler.QueueNow(deliveryItem, pipelineGroup+"/up")
	seen := map[string]int{}
	for len(seen) < 2 {
		seen[awaitSample(t, published)]++
	}
	if seen[deliveryItem] < 2 {
		scheduler.QueueNow(deliveryItem)
		awaitDeliverySample(t, published)
	}
	assertHealthyPipelineHistory(ctx, t, db, r)
	mu.Lock()
	bad = true
	mu.Unlock()
	scheduler.QueueNow(deliveryItem)
	awaitDeliverySample(t, published)
	assertPipelineFailure(t, r, fixtureMarker)
	metricsOut := httptest.NewRecorder()
	reg.Handler().
		ServeHTTP(metricsOut, httptest.NewRequestWithContext(ctx, http.MethodGet, "/metrics", nil))
	if !strings.Contains(
		metricsOut.Body.String(),
		`argus_probe_duration_seconds{collection="probes/pipeline",item="delivery"}`,
	) {
		t.Fatal("probe duration metric missing")
	}
}

func assertHealthyPipelineHistory(
	ctx context.Context,
	t *testing.T,
	db *store.Store,
	r *runner.Runner,
) {
	t.Helper()
	rows, err := db.History(ctx, store.ItemKey{Collection: pipelineGroup, Item: "delivery"}, nil, 5)
	if err != nil || len(rows) < 2 || !rows[0].Healthy || !rows[1].Healthy ||
		rows[0].Latency == nil || rows[0].Timings.ConnectMS == nil || rows[0].Timings.ResponseMS == nil {
		t.Fatalf("probe history: %#v, %v", rows, err)
	}
	assertPipelineTimings(t, r)
	if code, body := r.Lookup(pipelineGroup, time.Now()); code != http.StatusOK {
		t.Fatalf("healthy group returned %d: %+v", code, body)
	}
}

func assertPipelineTimings(t *testing.T, r *runner.Runner) {
	t.Helper()
	code, body := r.Lookup(deliveryItem, time.Now())
	envelope, ok := body.(result.Envelope)
	if !ok || code != http.StatusOK {
		t.Fatalf("probe result: %d %+v", code, body)
	}
	timings, ok := envelope.Values["timings"].(result.PhaseTimings)
	if !ok || timings.ConnectMS == nil || timings.ResponseMS == nil ||
		timings.ResolveMS != nil || timings.TLSMS != nil {
		t.Fatalf("HTTP timings for a literal address: %+v", timings)
	}
}

func awaitDeliverySample(t *testing.T, published <-chan string) {
	t.Helper()
	for {
		if awaitSample(t, published) == deliveryItem {
			return
		}
	}
}

func assertPipelineFailure(t *testing.T, r *runner.Runner, secret string) {
	t.Helper()
	code, body := r.Lookup(deliveryItem, time.Now())
	response, err := json.Marshal(body)
	if err != nil || code != http.StatusServiceUnavailable ||
		!strings.Contains(string(response), "mismatch(data.result)") ||
		strings.Contains(string(response), secret) {
		t.Fatalf("failed delivery probe: %d %s, %v", code, response, err)
	}
	code, body = r.Lookup(pipelineGroup+"/up", time.Now())
	if code != http.StatusOK {
		t.Fatalf("other item changed after a delivery failure: %d %+v", code, body)
	}
	code, body = r.Lookup(deliveryItem, time.Now().Add(4*time.Minute))
	envelope, ok := body.(result.Envelope)
	if !ok || code != http.StatusServiceUnavailable || envelope.Results["collection"] != "stale" {
		t.Fatalf("stale sample returned %d %+v", code, body)
	}
}

func pipelineItem(name, path, assertion string, expected any) map[string]any {
	return map[string]any{
		"name": name, "kind": "http", "url": path, "resolver": "system",
		"expect": map[string]any{"body": []map[string]any{
			{"path": "status", "equals": "success"},
			{"path": "data.resultType", "equals": "vector"},
			{"path": assertion, "equals": expected},
		}},
	}
}

func awaitSample(t *testing.T, received <-chan string) string {
	t.Helper()
	select {
	case name := <-received:
		return name
	case <-time.After(5 * time.Second):
		t.Fatal("no probe sample received")
		return ""
	}
}

type testBot struct {
	sent chan telegram.Part
}

func (b testBot) Send(_ context.Context, part telegram.Part, _ bool) telegram.Outcome {
	select {
	case b.sent <- part:
	default:
	}
	return telegram.Outcome{Code: telegram.OK}
}

func (testBot) CheckChat(context.Context) telegram.Outcome {
	return telegram.Outcome{Code: telegram.OK}
}

func (testBot) Fingerprint([]byte) (string, telegram.Code) {
	return "fixture", telegram.OK
}

func (testBot) Health() telegram.Health { return telegram.Health{} }

type internetDialerFunc func(context.Context, string, string) (net.Conn, error)

func (f internetDialerFunc) DialContext(
	ctx context.Context,
	protocol, address string,
) (net.Conn, error) {
	return f(ctx, protocol, address)
}

func TestInternetGateReturnsWhenEitherTCPPathAnswers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		done := make(chan struct{})
		run := internetProbe([]string{"192.0.2.2", "192.0.2.3:53"}, internetDialerFunc(
			func(ctx context.Context, protocol, address string) (net.Conn, error) {
				if protocol != "tcp" {
					t.Errorf("protocol %s", protocol)
				}
				if address == "192.0.2.2:53" {
					<-ctx.Done()
					close(done)
					return nil, ctx.Err()
				}
				a, b := net.Pipe()
				_ = b.Close()
				return a, nil
			},
		))
		start := time.Now()
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		out := run(ctx, probe.Attempt{StartedAt: start})
		if out[connectDimension] != result.OK || time.Since(start) != 0 {
			t.Fatalf("fallback waited for blackholed resolver: %v", out)
		}
		<-done
	})
}
