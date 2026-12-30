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

const githubBatchSize = 25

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
	ctx context.Context, clock func() time.Time, entries []config.UpstreamEntry, p *pass,
) {
	token := readToken(c.tokenFile)
	if token == "" {
		p.fail(entries, runner.Fail("github_token_unavailable"))
		return
	}
	for batch := range slices.Chunk(entries, githubBatchSize) {
		if clock().Before(c.githubBlockedUntil) {
			p.fail(batch, runner.Fail(rateLimited))
			continue
		}
		if err := c.githubBatch(ctx, clock, batch, token, p); err != nil {
			p.fail(batch, err)
		}
	}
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
	p *pass,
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
	return c.acceptGitHubBatch(resp.Header, now, batch, reply, p)
}

// acceptGitHubBatch fails the batch only for problems GitHub does not attribute
// to one of its repositories.
func (c *Check) acceptGitHubBatch(
	headers http.Header, now time.Time, batch []config.UpstreamEntry, reply githubResponse, p *pass,
) error {
	problems := make(map[string]githubProblem, len(reply.Errors))
	for _, problem := range reply.Errors {
		if problem.throttled(headers) {
			c.rememberGitHubLimit(headers, now, true)
			return runner.Fail(rateLimited)
		}
		var alias string
		if len(problem.Path) == 0 || json.Unmarshal(problem.Path[0], &alias) != nil {
			return runner.Fail(apiError)
		}
		if _, ok := reply.Data[alias]; !ok {
			return runner.Fail(invalidResponse)
		}
		if first, ok := problems[alias]; !ok || first.missing() {
			problems[alias] = problem
		}
	}
	if len(reply.Data) != len(batch) {
		return runner.Fail(invalidResponse)
	}
	for i, entry := range batch {
		alias := githubAlias(i)
		repo, err := readGitHubRepository(entry, reply.Data, alias, problems)
		if err != nil {
			p.failures[entry.Repository] = err
			continue
		}
		p.read[entry.Repository] = repo
	}
	return nil
}

func (p githubProblem) missing() bool { return p.Type == "NOT_FOUND" && len(p.Path) == 1 }

func readGitHubRepository(
	entry config.UpstreamEntry, data map[string]*githubRepository, alias string,
	problems map[string]githubProblem,
) (repository, error) {
	repo, ok := data[alias]
	if problem, failed := problems[alias]; failed {
		switch {
		case !problem.missing():
			return repository{}, runner.Fail(apiError)
		case repo != nil:
			return repository{}, runner.Fail(invalidResponse)
		default:
			return repository{missing: true}, nil
		}
	}
	if !ok || repo == nil || repo.Archived == nil ||
		!config.UpstreamRepository(repo.NameWithOwner) {
		return repository{}, runner.Fail(invalidResponse)
	}
	return repo.metadata(entry.Repository), nil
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
