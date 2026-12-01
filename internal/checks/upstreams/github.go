package upstreams

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/zekihan/argus/internal/config"
	"github.com/zekihan/argus/internal/runner"
)

const githubBatchSize = 100

type githubRepository struct {
	Archived      *bool  `json:"isArchived"`
	NameWithOwner string `json:"nameWithOwner"`
	DefaultBranch *struct {
		Target *struct {
			CommittedDate *time.Time `json:"committedDate"`
		} `json:"target"`
	} `json:"defaultBranchRef"`
	LatestRelease *struct {
		PublishedAt *time.Time `json:"publishedAt"`
	} `json:"latestRelease"`
}

type githubResponse struct {
	Data   map[string]*githubRepository `json:"data"`
	Errors []githubProblem              `json:"errors"`
}

type githubProblem struct {
	Type       string            `json:"type"`
	Message    string            `json:"message"`
	Path       []json.RawMessage `json:"path"`
	Extensions struct {
		Code string `json:"code"`
	} `json:"extensions"`
}

func (p githubProblem) throttled(headers http.Header) bool {
	message := strings.ToLower(p.Message)
	return p.Type == "RATE_LIMITED" || p.Extensions.Code == "RATE_LIMITED" ||
		strings.Contains(message, "secondary rate limit") ||
		strings.Contains(message, "rate limit exceeded") ||
		(headers.Get("X-Ratelimit-Remaining") == "0" && p.Type != "NOT_FOUND") ||
		headers.Get("Retry-After") != ""
}

func (c *Check) github(
	ctx context.Context, clock func() time.Time, entries []config.UpstreamEntry,
	repositories map[string]repository,
) error {
	token := readToken(c.tokenFile)
	if token == "" {
		return runner.Fail("github_token_unavailable")
	}
	for batch := range slices.Chunk(entries, githubBatchSize) {
		if clock().Before(c.githubBlockedUntil) {
			return runner.Fail(rateLimited)
		}
		if err := c.githubBatch(ctx, clock, batch, token, repositories); err != nil {
			return err
		}
	}
	return nil
}

func readToken(path string) string {
	const budget = 4096
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, budget+1))
	if err != nil || len(data) > budget {
		return ""
	}
	token := strings.TrimSpace(string(data))
	if !githubTokenPattern.MatchString(token) {
		return ""
	}
	return token
}

var githubTokenPattern = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

func githubAlias(index int) string { return "repo" + strconv.Itoa(index) }

func githubQuery(entries []config.UpstreamEntry) string {
	var query strings.Builder
	query.WriteString("query {\n")
	for i, entry := range entries {
		owner, repo, _ := strings.Cut(entry.Repository, "/")
		fmt.Fprintf(&query, "%s: repository(owner: %q, name: %q, followRenames: true) {\n"+
			"  isArchived nameWithOwner\n"+
			"  defaultBranchRef { target { ... on Commit { committedDate } } }\n"+
			"  latestRelease { publishedAt }\n"+
			"}\n", githubAlias(i), owner, repo)
	}
	query.WriteString("}")
	return query.String()
}

func (c *Check) githubBatch(
	ctx context.Context, clock func() time.Time, batch []config.UpstreamEntry, token string,
	repositories map[string]repository,
) error {
	body, err := json.Marshal(map[string]string{"query": githubQuery(batch)})
	if err != nil {
		return runner.Fail(apiError)
	}
	req, err := http.NewRequestWithContext(
		ctx, http.MethodPost, "https://"+githubAPI+"/graphql", strings.NewReader(string(body)),
	)
	if err != nil {
		return runner.Fail(apiError)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := c.do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	now := clock()
	limited := githubLimitResponse(resp)
	c.rememberGitHubLimit(resp.Header, now, limited || resp.StatusCode == http.StatusForbidden)
	if resp.StatusCode != http.StatusOK {
		if limited {
			return runner.Fail(rateLimited)
		}
		return runner.Fail(apiError)
	}
	var reply githubResponse
	if err := decodeResponse(resp.Body, &reply); err != nil {
		return err
	}
	return c.acceptGitHubBatch(resp.Header, now, batch, reply, repositories)
}

func (c *Check) acceptGitHubBatch(
	headers http.Header, now time.Time, batch []config.UpstreamEntry,
	reply githubResponse, repositories map[string]repository,
) error {
	missing := make(map[string]bool, len(reply.Errors))
	for _, problem := range reply.Errors {
		if problem.throttled(headers) {
			c.rememberGitHubLimit(headers, now, true)
			return runner.Fail(rateLimited)
		}
		var alias string
		if problem.Type != "NOT_FOUND" || len(problem.Path) != 1 ||
			json.Unmarshal(problem.Path[0], &alias) != nil {
			return runner.Fail(apiError)
		}
		if repo, ok := reply.Data[alias]; !ok || repo != nil || missing[alias] {
			return runner.Fail(invalidResponse)
		}
		missing[alias] = true
	}
	return readGitHubRepositories(batch, reply.Data, missing, repositories)
}

func readGitHubRepositories(
	batch []config.UpstreamEntry, data map[string]*githubRepository, missing map[string]bool,
	repositories map[string]repository,
) error {
	if len(data) != len(batch) {
		return runner.Fail(invalidResponse)
	}
	for i, entry := range batch {
		alias := githubAlias(i)
		if missing[alias] {
			repositories[entry.Repository] = repository{missing: true}
			continue
		}
		repo, ok := data[alias]
		if !ok || repo == nil || repo.Archived == nil ||
			!config.UpstreamRepository(repo.NameWithOwner) {
			return runner.Fail(invalidResponse)
		}
		repositories[entry.Repository] = repo.metadata(entry.Repository)
	}
	return nil
}

func (r *githubRepository) metadata(name string) repository {
	repo := repository{archived: *r.Archived, renamed: name != r.NameWithOwner}
	if r.DefaultBranch != nil && r.DefaultBranch.Target != nil {
		repo.commit = r.DefaultBranch.Target.CommittedDate
	}
	if r.LatestRelease != nil {
		repo.release = r.LatestRelease.PublishedAt
	}
	return repo
}

func githubLimitResponse(resp *http.Response) bool {
	return resp.StatusCode == http.StatusTooManyRequests || resp.Header.Get("Retry-After") != "" ||
		(resp.StatusCode != http.StatusOK && resp.Header.Get("X-Ratelimit-Remaining") == "0")
}

func (c *Check) rememberGitHubLimit(headers http.Header, now time.Time, limited bool) {
	remaining := headers.Get("X-Ratelimit-Remaining")
	if !limited && remaining != "0" {
		return
	}

	var until time.Time
	retry := headers.Get("Retry-After")
	if seconds, err := strconv.ParseInt(retry, 10, 32); err == nil && seconds > 0 {
		until = now.Add(time.Duration(seconds) * time.Second)
	} else if at, err := http.ParseTime(retry); err == nil {
		until = at
	}
	if remaining == "0" {
		if reset, err := strconv.ParseInt(headers.Get("X-Ratelimit-Reset"), 10, 64); err == nil {
			if at := time.Unix(reset, 0); at.After(until) {
				until = at
			}
		}
	}
	if !until.After(now) {
		until = now.Add(time.Minute)
	}
	if until.After(c.githubBlockedUntil) {
		c.githubBlockedUntil = until
	}
}
