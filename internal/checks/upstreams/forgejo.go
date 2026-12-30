package upstreams

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/zekihan/argus/internal/config"
	"github.com/zekihan/argus/internal/runner"
)

type forgejoRepository struct {
	Archived      *bool  `json:"archived"`
	Empty         bool   `json:"empty"`
	FullName      string `json:"full_name"`
	DefaultBranch string `json:"default_branch"`
}

type forgejoReply struct {
	found, redirected bool
}

// forgejoEntries skips the rest of a host once the host itself is unavailable,
// so a dead forge costs one request timeout instead of one per repository.
func (c *Check) forgejoEntries(ctx context.Context, entries []config.UpstreamEntry, p *pass) {
	down := make(map[string]error)
	for _, entry := range entries {
		host := strings.ToLower(entry.Host)
		if err := down[host]; err != nil {
			p.failures[entry.Repository] = err
			continue
		}
		repo, err := c.forgejo(ctx, entry)
		if err == nil {
			p.read[entry.Repository] = repo
			continue
		}
		p.failures[entry.Repository] = err
		switch runner.Code(err) {
		case apiUnreachable, rateLimited, runner.Code(context.DeadlineExceeded):
			down[host] = err
		}
	}
}

func (c *Check) forgejo(ctx context.Context, entry config.UpstreamEntry) (repository, error) {
	api := "https://" + strings.ToLower(entry.Host) + forgejoRepoPath
	var metadata forgejoRepository
	resp, err := c.forgejoGET(ctx, api+entry.Repository, &metadata)
	if err != nil {
		return repository{}, err
	}
	if !resp.found {
		return repository{missing: true}, nil
	}
	if metadata.Archived == nil || !config.UpstreamRepository(metadata.FullName) {
		return repository{}, runner.Fail(invalidResponse)
	}
	repo := repository{
		archived: *metadata.Archived,
		renamed:  metadata.FullName != entry.Repository || resp.redirected,
	}
	if repo.archived {
		return repo, nil
	}
	return c.forgejoActivity(ctx, api+metadata.FullName, metadata, repo)
}

func (c *Check) forgejoActivity(
	ctx context.Context, endpoint string, metadata forgejoRepository, repo repository,
) (repository, error) {
	if !metadata.Empty {
		date, err := c.forgejoCommit(ctx, endpoint, metadata.DefaultBranch)
		if err != nil {
			return repository{}, err
		}
		repo.commit = date
	}
	var release struct {
		PublishedAt *time.Time `json:"published_at"`
	}
	resp, err := c.forgejoGET(ctx, endpoint+"/releases/latest", &release)
	if err != nil {
		return repository{}, err
	}
	if resp.found && release.PublishedAt == nil {
		return repository{}, runner.Fail(invalidResponse)
	}
	repo.release = release.PublishedAt
	return repo, nil
}

func (c *Check) forgejoCommit(ctx context.Context, endpoint, branch string) (*time.Time, error) {
	if branch == "" || branch == "." || strings.Contains(branch, "..") ||
		strings.ContainsAny(branch, "\\\x00") {
		return nil, runner.Fail(invalidResponse)
	}
	var reply struct {
		Commit struct {
			Timestamp *time.Time `json:"timestamp"`
		} `json:"commit"`
	}
	resp, err := c.forgejoGET(ctx, endpoint+"/branches/"+url.PathEscape(branch), &reply)
	if err != nil {
		return nil, err
	}
	if !resp.found || reply.Commit.Timestamp == nil {
		return nil, runner.Fail(invalidResponse)
	}
	return reply.Commit.Timestamp, nil
}

func (c *Check) forgejoGET(ctx context.Context, endpoint string, value any) (forgejoReply, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return forgejoReply{}, runner.Fail(apiError)
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.do(req)
	if err != nil {
		return forgejoReply{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusOK:
		reply := forgejoReply{found: true, redirected: resp.Request.URL.Path != req.URL.Path}
		return reply, decodeResponse(resp.Body, value)
	case http.StatusNotFound:
		return forgejoReply{}, nil
	case http.StatusTooManyRequests:
		return forgejoReply{}, runner.Fail(rateLimited)
	default:
		return forgejoReply{}, runner.Fail(apiError)
	}
}
