// Package upstreams checks the maintenance status of configured source repositories.
package upstreams

import (
	"context"
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/zekihan/argus/internal/config"
	"github.com/zekihan/argus/internal/result"
	"github.com/zekihan/argus/internal/runner"
)

const name = "upstreams"

var dimensions = []string{"archived", "found", "renamed", "source", "stale"}

type Check struct {
	entries   []config.UpstreamEntry
	tokenFile string
	userAgent string
	client    *http.Client

	// The runner serializes collection calls.
	githubBlockedUntil time.Time
	retryDelay         time.Duration
	partial            bool                  // The last pass could not read every source.
	known              map[string]repository // Last successful reading of each repository.
}

type repository struct {
	commit, release *time.Time
	missing         bool
	archived        bool
	renamed         bool
}

// pass gathers one collection: each public entry ends up read or failed.
type pass struct {
	read     map[string]repository
	failures map[string]error
}

func (p *pass) fail(entries []config.UpstreamEntry, err error) {
	for _, entry := range entries {
		p.failures[entry.Repository] = err
	}
}

func New(cfg config.Upstreams, timeout time.Duration) *Check {
	return &Check{
		entries:   slices.Clone(cfg.Entries()),
		tokenFile: cfg.GitHubTokenFile,
		userAgent: cfg.UserAgent,
		client:    &http.Client{Timeout: timeout, CheckRedirect: redirectPolicy},
	}
}

func (c *Check) Name() string { return name }

// NextPollDelay backs off consecutive passes that could not read every source.
// Verdicts about a repository are successful samples.
func (c *Check) NextPollDelay(interval time.Duration, now time.Time, err error) time.Duration {
	delay := interval
	switch {
	case err == nil && !c.partial:
		c.retryDelay = 0
	case c.retryDelay == 0:
		c.retryDelay = min(10*time.Minute, interval)
		delay = c.retryDelay
	default:
		c.retryDelay += min(c.retryDelay, interval-c.retryDelay)
		delay = c.retryDelay
	}
	return max(delay, c.githubBlockedUntil.Sub(now))
}

func (c *Check) Describe() []result.Collection {
	items := make([]result.Item, len(c.entries))
	for i, entry := range c.entries {
		items[i].Target = entry.Repository
	}
	return []result.Collection{{Route: name, Check: name, Dimensions: dimensions, Items: items}}
}

// Collect reads every source it can. A source, batch or repository that cannot be
// read fails only its own entries; the collection fails when nothing was read.
func (c *Check) Collect(ctx context.Context, clock func() time.Time) ([]result.Collection, error) {
	p := &pass{read: make(map[string]repository), failures: make(map[string]error)}
	var github, forgejo []config.UpstreamEntry
	for _, entry := range c.entries {
		switch {
		case entry.Private:
		case entry.GitHub():
			github = append(github, entry)
		default:
			forgejo = append(forgejo, entry)
		}
	}
	if len(github) != 0 {
		c.github(ctx, clock, github, p)
	}
	c.forgejoEntries(ctx, forgejo, p)
	c.partial = len(p.failures) != 0
	if c.partial && len(p.read) == 0 {
		return nil, collectionFailure(github, forgejo, p)
	}
	if c.known == nil {
		c.known = make(map[string]repository, len(p.read))
	}
	maps.Copy(c.known, p.read)

	collections := c.Describe()
	now := clock()
	for i, entry := range c.entries {
		c.evaluate(&collections[0].Items[i], entry, p.failures[entry.Repository], now)
	}
	return collections, nil
}

func collectionFailure(github, forgejo []config.UpstreamEntry, p *pass) error {
	source, entries := "github", github
	if len(entries) == 0 {
		source, entries = "forgejo", forgejo
	}
	return &runner.FailureError{
		Code:   runner.Code(p.failures[entries[0].Repository]),
		Source: source,
	}
}

func (c *Check) evaluate(
	item *result.Item, entry config.UpstreamEntry, failure error, now time.Time,
) {
	item.Results = map[string]string{
		"found": result.NA, "archived": result.NA, "renamed": result.NA, "source": result.NA,
		"stale": result.NA,
	}
	if entry.Private {
		return
	}
	item.Results["source"] = result.OK
	if failure != nil {
		item.Results["source"] = result.Reason(runner.Code(failure))
	}
	// An unreadable repository keeps its last verdicts, so an outage neither
	// resolves nor raises them.
	repo, ok := c.known[entry.Repository]
	if !ok {
		return
	}
	if repo.missing {
		item.Results["found"] = result.Reason("missing")
		return
	}
	item.Results["found"] = result.OK
	item.Results["archived"] = verdict(repo.archived, "archived")
	item.Results["renamed"] = verdict(repo.renamed, "renamed")
	if !repo.archived {
		evaluateActivity(item, entry.StaleAfterDays, repo, now)
	}
}

func verdict(failing bool, code string) string {
	if failing {
		return result.Reason(code)
	}
	return result.OK
}

func evaluateActivity(item *result.Item, override *int, repo repository, now time.Time) {
	threshold := config.UpstreamsDefaultStaleAfterDays
	if override != nil {
		threshold = *override
	}
	item.Values = map[string]any{"staleAfterDays": threshold}
	if repo.commit != nil {
		item.Values["lastCommitAt"] = repo.commit.UTC()
	}
	if repo.release != nil {
		item.Values["latestReleaseAt"] = repo.release.UTC()
	}
	latest := newestActivity(repo.commit, repo.release)
	switch {
	case latest == nil:
		item.Results["stale"] = result.Reason("no_activity")
	case latest.After(now):
		item.Results["stale"] = result.Reason("invalid_timestamp", result.Time(*latest))
	default:
		age := now.Sub(*latest).Hours() / 24
		item.Values["ageDays"] = age
		item.Results["stale"] = result.OK
		if age > float64(threshold) {
			item.Results["stale"] = result.Reason(
				"stale",
				result.Days(age),
				result.Days(float64(threshold)),
			)
		}
	}
}

func newestActivity(commit, release *time.Time) *time.Time {
	if commit == nil || (release != nil && release.After(*commit)) {
		return release
	}
	return commit
}
