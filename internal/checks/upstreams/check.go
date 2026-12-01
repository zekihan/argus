// Package upstreams checks the maintenance status of configured source repositories.
package upstreams

import (
	"context"
	"net/http"
	"slices"
	"time"

	"github.com/zekihan/argus/internal/config"
	"github.com/zekihan/argus/internal/result"
	"github.com/zekihan/argus/internal/runner"
)

const name = "upstreams"

var dimensions = []string{"archived", "found", "renamed", "stale"}

type Check struct {
	entries   []config.UpstreamEntry
	tokenFile string
	client    *http.Client

	// The runner serializes collection calls.
	githubBlockedUntil time.Time
	retryDelay         time.Duration
}

type repository struct {
	commit, release *time.Time
	missing         bool
	archived        bool
	renamed         bool
}

func New(cfg config.Upstreams, timeout time.Duration) *Check {
	return &Check{
		entries:   slices.Clone(cfg.Entries()),
		tokenFile: cfg.GitHubTokenFile,
		client:    &http.Client{Timeout: timeout, CheckRedirect: redirectPolicy},
	}
}

func (c *Check) Name() string { return name }

// NextPollDelay backs off consecutive collection failures, all of which
// indicate infrastructure trouble. Repository failures are successful samples.
func (c *Check) NextPollDelay(interval time.Duration, now time.Time, err error) time.Duration {
	delay := interval
	switch {
	case err == nil:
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

func (c *Check) Collect(ctx context.Context, clock func() time.Time) ([]result.Collection, error) {
	repositories := make(map[string]repository, len(c.entries))
	var github []config.UpstreamEntry
	for _, entry := range c.entries {
		switch {
		case entry.Private:
			continue
		case entry.GitHub():
			github = append(github, entry)
		default:
			repo, err := c.forgejo(ctx, entry)
			if err != nil {
				return nil, &runner.FailureError{Code: runner.Code(err), Source: "forgejo"}
			}
			repositories[entry.Repository] = repo
		}
	}
	if len(github) != 0 {
		if err := c.github(ctx, clock, github, repositories); err != nil {
			return nil, &runner.FailureError{Code: runner.Code(err), Source: "github"}
		}
	}
	collections := c.Describe()
	now := clock()
	for i, entry := range c.entries {
		evaluate(&collections[0].Items[i], entry, repositories[entry.Repository], now)
	}
	return collections, nil
}

func evaluate(item *result.Item, entry config.UpstreamEntry, repo repository, now time.Time) {
	item.Results = map[string]string{
		"found": result.NA, "archived": result.NA, "renamed": result.NA, "stale": result.NA,
	}
	if entry.Private {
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
