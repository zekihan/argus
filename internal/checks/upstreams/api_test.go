package upstreams

import (
	"fmt"
	"net/http"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zekihan/argus/internal/config"
	"github.com/zekihan/argus/internal/result"
	"github.com/zekihan/argus/internal/runner"
)

func TestForgejo(t *testing.T) {
	const host = "codeberg.org"
	entries := []config.UpstreamEntry{
		{Repository: "forgejo/old", Host: host},
		{Repository: "forgejo/archived", Host: host},
		{Repository: "forgejo/missing", Host: host},
		{Repository: "forgejo/empty", Host: host},
		{Repository: "forgejo/private", Host: host, Private: true},
	}
	ch := fixture(t, entries, func(w http.ResponseWriter, req *http.Request) {
		if req.Host != host || req.Method != http.MethodGet ||
			req.Header.Get("Authorization") != "" {
			t.Error("unexpected Forgejo API request")
		}
		switch req.URL.EscapedPath() {
		case forgejoRepoPath + "forgejo/old":
			http.Redirect(w, req, forgejoRepoPath+"forgejo/new", http.StatusMovedPermanently)
		case forgejoRepoPath + "forgejo/new":
			fmt.Fprint(
				w,
				`{"archived":false,"full_name":"forgejo/new","default_branch":"release/main"}`,
			)
		case forgejoRepoPath + "forgejo/new/branches/release%2Fmain":
			fmt.Fprint(w, `{"commit":{"timestamp":"2025-01-01T00:00:00Z"}}`)
		case forgejoRepoPath + "forgejo/new/releases/latest":
			fmt.Fprint(w, `{"published_at":"2026-10-01T00:00:00Z"}`)
		case forgejoRepoPath + "forgejo/archived":
			fmt.Fprint(w, `{"archived":true,"full_name":"forgejo/archived"}`)
		case forgejoRepoPath + "forgejo/empty":
			fmt.Fprint(
				w,
				`{"archived":false,"full_name":"forgejo/empty","empty":true,"default_branch":"main"}`,
			)
		case forgejoRepoPath + "forgejo/missing", forgejoRepoPath + "forgejo/empty/releases/latest":
			http.Error(w, fixtureToken, http.StatusNotFound)
		default:
			t.Errorf("unexpected request to %s", req.URL.EscapedPath())
			http.Error(w, fixtureToken, http.StatusNotFound)
		}
	})
	c := collect(t, ch)
	requireResult(t, c, "forgejo/old", "renamed", "renamed")
	requireResult(t, c, "forgejo/old", "stale", result.OK)
	requireResult(t, c, "forgejo/archived", "archived", "archived")
	requireResult(t, c, "forgejo/archived", "stale", result.NA)
	requireResult(t, c, "forgejo/missing", "found", "missing")
	requireResult(t, c, "forgejo/empty", "stale", "no_activity")
	requireResult(t, c, "forgejo/private", "found", result.NA)
}

func TestForgejoActivityFailureFailsCollection(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusForbidden, http.StatusTooManyRequests} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			entries := []config.UpstreamEntry{{Repository: "forgejo/repo", Host: "codeberg.org"}}
			ch := fixture(t, entries, func(w http.ResponseWriter, req *http.Request) {
				if req.URL.Path == forgejoRepoPath+"forgejo/repo" {
					fmt.Fprint(
						w,
						`{"archived":false,"full_name":"forgejo/repo","default_branch":"main"}`,
					)
					return
				}
				http.Error(w, fixtureToken, status)
			})
			codes := map[int]string{
				http.StatusNotFound:        invalidResponse,
				http.StatusForbidden:       apiError,
				http.StatusTooManyRequests: rateLimited,
			}
			checkResponseWithRunner(t, ch, codes[status], "forgejo")
		})
	}
}

func TestGitHubCollectionFailuresAndHygiene(t *testing.T) {
	entries := []config.UpstreamEntry{{Repository: "org/repo"}}
	for _, tc := range []struct {
		name, body, code string
		status           int
	}{
		{"502 bad gateway", fixtureToken, apiError, http.StatusBadGateway},
		{"forbidden", fixtureToken, apiError, http.StatusForbidden},
		{"unauthorized", fixtureToken, apiError, http.StatusUnauthorized},
		{"malformed JSON", fixtureToken, invalidResponse, http.StatusOK},
		{"unexpected GraphQL error", `{"errors":[{"type":"FORBIDDEN","message":"` + fixtureToken + `"}]}`, apiError, http.StatusOK},
		{"null without missing error", `{"data":{"repo0":null}}`, invalidResponse, http.StatusOK},
		{"absent alias", `{"data":{}}`, invalidResponse, http.StatusOK},
		{"wrong missing alias", `{"data":{"repo0":null},"errors":[{"type":"NOT_FOUND","path":["repo1"]}]}`, invalidResponse, http.StatusOK},
		{"nested missing path", `{"data":{"repo0":null},"errors":[{"type":"NOT_FOUND","path":["repo0","latestRelease"]}]}`, apiError, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ch := fixture(t, entries, func(w http.ResponseWriter, req *http.Request) {
				checkGitHubRequest(t, req)
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			})
			checkResponseWithRunner(t, ch, tc.code, "github")
		})
	}
}

func TestGitHubDoesNotFollowRedirects(t *testing.T) {
	for _, location := range []string{"https://codeberg.org/api/v1/repos/org/repo", "/other"} {
		t.Run(location, func(t *testing.T) {
			ch := fixture(
				t,
				[]config.UpstreamEntry{{Repository: "org/repo"}},
				func(w http.ResponseWriter, req *http.Request) {
					checkGitHubRequest(t, req)
					http.Redirect(w, req, location, http.StatusTemporaryRedirect)
				},
			)
			checkResponseWithRunner(t, ch, apiError, "github")
		})
	}
}

func TestGitHubRateLimitDelaysNextRequest(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
		headers    map[string]string
		delay      time.Duration
	}{
		{"primary", `{"errors":[{"message":"` + fixtureToken + `"}]}`, http.StatusOK, map[string]string{
			"X-Ratelimit-Remaining": "0",
			"X-Ratelimit-Reset":     strconv.FormatInt(sampleTime.Add(11*time.Minute).Unix(), 10),
		}, 11 * time.Minute},
		{"secondary", fixtureToken, http.StatusForbidden, map[string]string{"Retry-After": "180"}, 3 * time.Minute},
		{"no headers", fixtureToken, http.StatusTooManyRequests, nil, time.Minute},
		{"GraphQL code", `{"errors":[{"type":"RATE_LIMITED","message":"` + fixtureToken + `"}]}`, http.StatusOK, nil, time.Minute},
		{"GraphQL secondary throttle", `{"errors":[{"message":"You have exceeded a secondary rate limit."}]}`, http.StatusOK, nil, time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			ch := fixture(
				t,
				[]config.UpstreamEntry{{Repository: "org/repo"}},
				func(w http.ResponseWriter, req *http.Request) {
					checkGitHubRequest(t, req)
					calls.Add(1)
					for key, value := range tc.headers {
						w.Header().Set(key, value)
					}
					w.WriteHeader(tc.status)
					fmt.Fprint(w, tc.body)
				},
			)
			for _, offset := range []time.Duration{0, tc.delay - time.Second, tc.delay} {
				_, err := ch.Collect(
					t.Context(),
					func() time.Time { return sampleTime.Add(offset) },
				)
				if err == nil || runner.Code(err) != rateLimited {
					t.Fatalf("collect at %v: %v", offset, err)
				}
			}
			if calls.Load() != 2 {
				t.Fatalf("got %d HTTP requests, want 2", calls.Load())
			}
		})
	}
}

func TestGitHubStopsBatchingWhenBudgetExhausted(t *testing.T) {
	entries := make([]config.UpstreamEntry, 26)
	for i := range entries {
		entries[i].Repository = "org/repo-" + strconv.Itoa(i)
	}
	var calls atomic.Int32
	ch := fixture(t, entries, func(w http.ResponseWriter, req *http.Request) {
		checkGitHubRequest(t, req)
		calls.Add(1)
		w.Header().Set("X-Ratelimit-Remaining", "0")
		fmt.Fprint(w, `{"data":{`)
		for i, entry := range entries[:25] {
			if i > 0 {
				fmt.Fprint(w, ",")
			}
			fmt.Fprintf(
				w,
				`%q:{"nameWithOwner":%q,"isArchived":true}`,
				githubAlias(i),
				entry.Repository,
			)
		}
		fmt.Fprint(w, "}}")
	})
	c := collect(t, ch)
	requireResult(t, c, "org/repo-24", "source", result.OK)
	requireResult(t, c, "org/repo-25", "source", rateLimited)
	if calls.Load() != 1 {
		t.Fatalf("got %d requests after the budget ran out, want 1", calls.Load())
	}
}

func TestOneSourceFailureLeavesTheOthersChecked(t *testing.T) {
	entries := []config.UpstreamEntry{
		{Repository: "org/repo"},
		{Repository: "forgejo/repo", Host: "codeberg.org"},
		{Repository: "forgejo/other", Host: "codeberg.org"},
	}
	for _, tc := range []struct {
		name, host, code string
		status           int
		failed, healthy  []string
	}{
		{"codeberg refuses", "codeberg.org", apiError, http.StatusForbidden, []string{"forgejo/repo", "forgejo/other"}, []string{"org/repo"}},
		{"codeberg limits", "codeberg.org", rateLimited, http.StatusTooManyRequests, []string{"forgejo/repo", "forgejo/other"}, []string{"org/repo"}},
		{"github down", githubAPI, apiError, http.StatusBadGateway, []string{"org/repo"}, []string{"forgejo/repo", "forgejo/other"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var down atomic.Bool
			var refused atomic.Int32
			ch := fixture(t, entries, func(w http.ResponseWriter, req *http.Request) {
				switch {
				case down.Load() && req.Host == tc.host:
					refused.Add(1)
					http.Error(w, fixtureToken, tc.status)
				case req.Host == githubAPI:
					fmt.Fprint(
						w,
						`{"data":{"repo0":{"nameWithOwner":"org/repo","isArchived":true}}}`,
					)
				case req.URL.Path == forgejoRepoPath+"forgejo/repo":
					fmt.Fprint(w, `{"archived":true,"full_name":"forgejo/repo"}`)
				default:
					fmt.Fprint(w, `{"archived":true,"full_name":"forgejo/other"}`)
				}
			})
			requireResult(t, collect(t, ch), tc.failed[0], "source", result.OK)

			down.Store(true)
			c := collect(t, ch)
			for _, target := range tc.failed {
				requireResult(t, c, target, "source", tc.code)
				requireResult(t, c, target, "archived", "archived")
			}
			for _, target := range tc.healthy {
				requireResult(t, c, target, "source", result.OK)
			}
			if tc.code == rateLimited && refused.Load() != 1 {
				t.Fatalf("%d requests to a rate-limited host, want 1", refused.Load())
			}
			requireNextPoll(t, ch, 10*time.Minute)
			down.Store(false)
			requireResult(t, collect(t, ch), tc.failed[0], "source", result.OK)
			requireNextPoll(t, ch, 6*time.Hour)
		})
	}
}

func requireNextPoll(t *testing.T, ch *Check, want time.Duration) {
	t.Helper()
	if got := ch.NextPollDelay(6*time.Hour, sampleTime, nil); got != want {
		t.Fatalf("next poll in %s, want %s", got, want)
	}
}

func TestGitHubProblemIsLimitedToItsRepositoryOrBatch(t *testing.T) {
	entries := make([]config.UpstreamEntry, githubBatchSize+2)
	for i := range entries {
		entries[i].Repository = "org/repo-" + strconv.Itoa(i)
	}
	var calls atomic.Int32
	ch := fixture(t, entries, func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		fmt.Fprint(
			w,
			`{"data":{"repo0":null,"repo1":{"nameWithOwner":"org/repo-26","isArchived":true}},`+
				`"errors":[{"type":"FORBIDDEN","message":"`+fixtureToken+`","path":["repo0"]}]}`,
		)
	})
	c := collect(t, ch)
	requireResult(t, c, "org/repo-0", "source", apiError)
	requireResult(t, c, "org/repo-0", "archived", result.NA)
	requireResult(t, c, "org/repo-25", "source", apiError)
	requireResult(t, c, "org/repo-26", "source", result.OK)
	requireResult(t, c, "org/repo-26", "archived", "archived")
}

func TestRequestsSendTheConfiguredUserAgent(t *testing.T) {
	entries := []config.UpstreamEntry{
		{Repository: "org/repo"}, {Repository: "forgejo/repo", Host: "codeberg.org"},
	}
	var agents []string
	ch := fixture(t, entries, func(w http.ResponseWriter, req *http.Request) {
		agents = append(agents, req.UserAgent())
		w.WriteHeader(http.StatusForbidden)
	})
	ch.userAgent = "Argus (+mailto:ops@example.com)"
	if _, err := ch.Collect(t.Context(), func() time.Time { return sampleTime }); err == nil {
		t.Fatal("a pass that read nothing must fail")
	}
	if len(agents) != 2 || agents[0] != ch.userAgent || agents[1] != ch.userAgent {
		t.Fatalf("user agents = %q", agents)
	}
}
