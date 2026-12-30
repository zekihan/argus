package upstreams

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/zekihan/argus/internal/config"
	"github.com/zekihan/argus/internal/result"
	"github.com/zekihan/argus/internal/runner"
)

const fixtureToken = "github_pat_fixtureCredential" //nolint:gosec // Synthetic test marker.

var sampleTime = time.Date(2026, time.December, 1, 0, 0, 0, 0, time.UTC)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func fixture(t *testing.T, entries []config.UpstreamEntry, handler http.HandlerFunc) *Check {
	t.Helper()
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte(fixtureToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ch := New(config.Upstreams{Catalog: entries, GitHubTokenFile: path}, time.Second*3)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	local, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	ch.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Scheme != "https" {
			return nil, fmt.Errorf("unexpected scheme %s", req.URL.Scheme)
		}
		localReq := req.Clone(req.Context())
		localReq.Host = req.URL.Host
		localReq.URL.Scheme, localReq.URL.Host = local.Scheme, local.Host
		resp, err := server.Client().Transport.RoundTrip(localReq)
		if err == nil {
			resp.Request = req
		}
		return resp, err
	})
	return ch
}

func collect(t *testing.T, ch *Check) result.Collection {
	t.Helper()
	collections, err := ch.Collect(t.Context(), func() time.Time { return sampleTime })
	if err != nil || len(collections) != 1 {
		t.Fatalf("collect: %d collections, err=%v", len(collections), err)
	}
	return collections[0]
}

func requireResult(t *testing.T, c result.Collection, target, dimension, want string) result.Item {
	t.Helper()
	item, ok := c.Find(target)
	if got := item.Results[dimension]; !ok || result.ReasonCode(got) != want && got != want {
		t.Fatalf("%s/%s=%q, want %q", target, dimension, got, want)
	}
	return item
}

func TestGitHubDimensionsAndPrivateEntries(t *testing.T) {
	override := 730
	entries := []config.UpstreamEntry{
		{Repository: "org/archived"},
		{Repository: "org/old-name"},
		{Repository: "org/missing"},
		{Repository: "org/old-commit"},
		{Repository: "org/old-release"},
		{Repository: "org/recent-commit"},
		{Repository: "org/recent-release"},
		{Repository: "org/stable", StaleAfterDays: &override, Comment: "Stable interface"},
		{Repository: "org/empty"},
		{Repository: "org/future"},
		{Repository: "org/private", Private: true, Comment: "Private", UpdateOwner: "Owner"},
	}
	ch := fixture(t, entries, func(w http.ResponseWriter, req *http.Request) {
		checkGitHubRequest(t, req)
		var input map[string]string
		if err := json.NewDecoder(req.Body).Decode(&input); err != nil {
			t.Error(err)
		}
		query := input["query"]
		if strings.Contains(query, "private") || strings.Count(query, ": repository(") != 10 ||
			strings.Contains(query, "pushedAt") || !strings.Contains(query, "followRenames: true") {
			t.Errorf("unexpected GraphQL query: %s", query)
		}
		data := map[string]any{
			"repo0": githubMetadata("org/archived", true, "", ""),
			"repo1": githubMetadata("org/"+fixtureToken, false, "2026-08-01T00:00:00Z", ""),
			"repo2": nil,
			"repo3": githubMetadata("org/old-commit", false, "2025-06-01T00:00:00Z", ""),
			"repo4": githubMetadata("org/old-release", false, "", "2025-06-01T00:00:00Z"),
			"repo5": githubMetadata(
				"org/recent-commit",
				false,
				"2026-09-01T00:00:00Z",
				"2025-06-01T00:00:00Z",
			),
			"repo6": githubMetadata(
				"org/recent-release",
				false,
				"2025-06-01T00:00:00Z",
				"2026-10-01T00:00:00Z",
			),
			"repo7": githubMetadata("org/stable", false, "2025-06-01T00:00:00Z", ""),
			"repo8": githubMetadata("org/empty", false, "", ""),
			"repo9": githubMetadata(
				"org/future",
				false,
				"2026-11-01T00:00:00Z",
				"2027-01-01T00:00:00Z",
			),
		}
		if err := json.NewEncoder(w).Encode(map[string]any{
			"data": data, "errors": []map[string]any{
				{"type": "NOT_FOUND", "path": []string{"repo2"}, "message": fixtureToken},
			},
		}); err != nil {
			t.Error(err)
		}
	})
	c := collect(t, ch)
	checkGitHubItems(t, c, len(entries))
}

func checkGitHubItems(t *testing.T, c result.Collection, count int) {
	t.Helper()
	if !slices.Equal(c.Dimensions, []string{"archived", "found", "renamed", "source", "stale"}) ||
		len(c.Items) != count {
		t.Fatalf("unexpected collection: %+v", c)
	}
	requireResult(t, c, "org/archived", "archived", "archived")
	requireResult(t, c, "org/archived", "stale", result.NA)
	requireResult(t, c, "org/missing", "found", "missing")
	for _, dim := range []string{"archived", "renamed", "stale"} {
		requireResult(t, c, "org/missing", dim, result.NA)
	}
	requireResult(t, c, "org/old-name", "renamed", "renamed")
	requireResult(t, c, "org/old-name", "found", result.OK)
	requireResult(t, c, "org/old-commit", "stale", "stale")
	requireResult(t, c, "org/old-release", "stale", "stale")
	requireResult(t, c, "org/recent-commit", "stale", result.OK)
	recent := requireResult(t, c, "org/recent-release", "stale", result.OK)
	if recent.Values["lastCommitAt"] == nil || recent.Values["latestReleaseAt"] == nil ||
		recent.Values["ageDays"] != float64(61) {
		t.Fatalf("activity values: %+v", recent.Values)
	}
	requireResult(t, c, "org/stable", "stale", result.OK)
	requireResult(t, c, "org/empty", "stale", "no_activity")
	requireResult(t, c, "org/future", "stale", "invalid_timestamp(2027-01-01T00:00:00Z)")
	for _, dim := range c.Dimensions {
		requireResult(t, c, "org/private", dim, result.NA)
	}
	data, err := json.Marshal(c)
	if err != nil || bytes.Contains(data, []byte(fixtureToken)) {
		t.Fatalf("unsafe result, marshal error: %v", err)
	}
}

func checkResponseWithRunner(t *testing.T, ch *Check, want, source string) {
	t.Helper()
	var logs bytes.Buffer
	r := runner.New(slog.New(slog.NewTextHandler(&logs, nil)), "test", nil, time.Minute)
	r.Add(ch, runner.Timing{Interval: time.Minute, Timeout: time.Second * 5, MaxAge: time.Hour})
	r.Refresh(t.Context(), name)
	status, body := r.Lookup(name, time.Now())
	envelope, ok := body.(result.Envelope)
	if !ok || status != http.StatusServiceUnavailable || envelope.Results["collection"] != want {
		t.Fatalf("status=%d body=%+v want collection=%s", status, body, want)
	}
	data, err := json.Marshal(body)
	if err != nil || bytes.Contains(data, []byte(fixtureToken)) ||
		strings.Contains(logs.String(), fixtureToken) {
		t.Fatalf("unsafe runner output, marshal error: %v", err)
	}
	if !strings.Contains(logs.String(), "source="+source) {
		t.Fatalf("missing source attribution in %s", &logs)
	}
}

func checkGitHubRequest(t *testing.T, req *http.Request) {
	t.Helper()
	if req.Host != githubAPI || req.URL.Path != "/graphql" || req.Method != http.MethodPost ||
		req.Header.Get("Authorization") != "Bearer "+fixtureToken {
		t.Error("unexpected GitHub API request")
	}
}

func githubMetadata(name string, archived bool, commit, release string) map[string]any {
	data := map[string]any{
		"nameWithOwner":    name,
		"isArchived":       archived,
		"defaultBranchRef": nil,
		"latestRelease":    nil,
	}
	if commit != "" {
		data["defaultBranchRef"] = map[string]any{
			"target": map[string]string{"committedDate": commit},
		}
	}
	if release != "" {
		data["latestRelease"] = map[string]string{"publishedAt": release}
	}
	return data
}

func TestGitHubChunksAt25(t *testing.T) {
	entries := make([]config.UpstreamEntry, 119)
	for i := range entries {
		entries[i].Repository = "org/repo-" + strconv.Itoa(i)
	}
	batches := make(chan int, len(entries))
	ch := fixture(t, entries, func(w http.ResponseWriter, req *http.Request) {
		checkGitHubRequest(t, req)
		var input map[string]string
		if err := json.NewDecoder(req.Body).Decode(&input); err != nil {
			t.Error(err)
		}
		query := input["query"]
		count := strings.Count(query, ": repository(")
		start := len(batches) * 25
		batches <- count
		data := make(map[string]any, count)
		for i := range count {
			entry := entries[start+i].Repository
			_, repo, _ := strings.Cut(entry, "/")
			if !strings.Contains(
				query,
				fmt.Sprintf(`%s: repository(owner: "org", name: %q,`, githubAlias(i), repo),
			) {
				t.Errorf("alias does not match %s", entry)
			}
			data[githubAlias(i)] = githubMetadata(entry, false, "2026-11-01T00:00:00Z", "")
		}
		if err := json.NewEncoder(w).Encode(map[string]any{"data": data}); err != nil {
			t.Error(err)
		}
	})
	c := collect(t, ch)
	close(batches)
	var counts []int
	for count := range batches {
		counts = append(counts, count)
	}
	if !slices.Equal(counts, []int{25, 25, 25, 25, 19}) || len(c.Items) != len(entries) {
		t.Fatalf("unexpected batches or item count (%d items)", len(c.Items))
	}
}

func TestRetryDelay(t *testing.T) {
	ch := &Check{}
	const interval = 6 * time.Hour
	for _, minutes := range []int{10, 20, 40, 80, 160, 320, 360, 360} {
		want := time.Duration(minutes) * time.Minute
		if got := ch.NextPollDelay(interval, sampleTime, context.DeadlineExceeded); got != want {
			t.Fatalf("delay = %s, want %s", got, want)
		}
	}
	if got := ch.NextPollDelay(interval, sampleTime, nil); got != interval {
		t.Fatalf("delay after success = %s, want %s", got, interval)
	}
	if got := ch.NextPollDelay(interval, sampleTime, runner.Fail(apiError)); got != 10*time.Minute {
		t.Fatalf("delay after next failure = %s", got)
	}
	ch.githubBlockedUntil = sampleTime.Add(7 * time.Hour)
	if got := ch.NextPollDelay(interval, sampleTime, runner.Fail(rateLimited)); got != 7*time.Hour {
		t.Fatalf("delay during rate-limit block = %s", got)
	}
	ch.NextPollDelay(interval, ch.githubBlockedUntil, nil)
	if got := ch.NextPollDelay(
		5*time.Minute,
		ch.githubBlockedUntil,
		runner.Fail(apiError),
	); got != 5*time.Minute {
		t.Fatalf("delay for short interval = %s", got)
	}
}

func TestUpstreamRequestTimeout(t *testing.T) {
	ch := New(config.Upstreams{
		Catalog: []config.UpstreamEntry{{Repository: "org/repo", Host: "codeberg.org"}},
	}, 30*time.Second)
	ch.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		deadline, ok := req.Context().Deadline()
		if !ok || time.Until(deadline) > 30*time.Second || time.Until(deadline) < 29*time.Second {
			t.Errorf("HTTP deadline = %s, want 30 seconds", time.Until(deadline))
		}
		return nil, context.DeadlineExceeded
	})
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	_, err := ch.Collect(ctx, time.Now)
	if code := runner.Code(err); code != "timeout" {
		t.Fatalf("collection error = %s, want timeout", code)
	}
}
