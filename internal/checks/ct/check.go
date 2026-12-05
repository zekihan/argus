// Package ct watches Certificate Transparency, through the Cert Spotter API,
// for publicly trusted certificates of the configured domains that neither
// cert-manager nor Cloudflare's edge accounts for. Such a certificate is the
// signal that a forged certificate exists.
package ct

import (
	"cmp"
	"context"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/zekihan/argus/internal/config"
	"github.com/zekihan/argus/internal/result"
	"github.com/zekihan/argus/internal/runner"
	"github.com/zekihan/argus/internal/store"
)

const (
	Route = "ct"

	// The minimum time between two polls of a domain, so an extra queued
	// refresh cannot poll before the regular interval.
	minRequestSpacing = 15 * time.Minute
	// The wait after a rate limit that names no Retry-After.
	limitBackoff = 30 * time.Minute
	// The longest server-requested wait honored. The feed staleness bound
	// still fails the check long before it ends.
	maxRetryAfter  = 24 * time.Hour
	maxListedNames = 50
	sourceStore    = "store"

	issuerDimension = "issuer"
)

// Every finding fails the key dimension; issuer and names say why
// Cloudflare's edge does not account for it.
var dimensions = []string{"key", issuerDimension, "names"}

var dnsLabel = regexp.MustCompile(`^[a-z0-9_-]{1,63}$`)

// Persistence is the store the check keeps its feed position and tracked
// issuances in, and where the certificates check records cert-manager keys.
type Persistence interface {
	CTCursor(ctx context.Context, domain string) (store.CTCursor, error)
	CTRecordPage(
		ctx context.Context, domain string, page []store.CTIssuance, after string, at time.Time,
	) error
	CTSynced(ctx context.Context, domain string, at time.Time) error
	CTIssuances(ctx context.Context, now time.Time) ([]store.CTIssuance, error)
	CTSettle(ctx context.Context, flag []string, now time.Time) error
}

type Check struct {
	domains      []string
	domainSet    map[string]bool
	tokenFile    string
	maxPages     int
	grace        time.Duration
	maxStale     time.Duration
	issuers      map[string]bool
	patterns     []string
	acknowledged map[string]bool
	db           Persistence
	client       *http.Client

	// The runner serializes collection calls.
	started      time.Time
	nextRequest  map[string]time.Time
	blockedUntil time.Time
	limited      bool
}

func New(cfg config.CT, db Persistence, timeout time.Duration) *Check {
	c := &Check{
		domains:      slices.Clone(cfg.Domains),
		domainSet:    map[string]bool{},
		tokenFile:    cfg.APITokenFile,
		maxPages:     cfg.MaxPagesPerPoll,
		grace:        time.Duration(cfg.KeyGraceSeconds) * time.Second,
		maxStale:     time.Duration(cfg.MaxStalenessSeconds) * time.Second,
		issuers:      map[string]bool{},
		patterns:     slices.Clone(cfg.CloudflareNames),
		acknowledged: map[string]bool{},
		db:           db,
		client:       &http.Client{Timeout: timeout, CheckRedirect: refuseRedirects},
		nextRequest:  map[string]time.Time{},
	}
	for _, domain := range cfg.Domains {
		c.domainSet[domain] = true
	}
	for _, issuer := range cfg.CloudflareIssuers {
		c.issuers[strings.ToLower(issuer)] = true
	}
	for _, cert := range cfg.Acknowledged {
		c.acknowledged[cert] = true
	}
	return c
}

func (c *Check) Name() string { return Route }

func (c *Check) Describe() []result.Collection {
	return []result.Collection{{Route: Route, Check: Route, Dimensions: dimensions}}
}

func (c *Check) Collect(ctx context.Context, clock func() time.Time) ([]result.Collection, error) {
	if c.started.IsZero() {
		c.started = clock()
	}
	if err := c.poll(ctx, clock); err != nil {
		return nil, err
	}
	now := clock()
	cursors := make(map[string]store.CTCursor, len(c.domains))
	for _, domain := range c.domains {
		cursor, err := c.db.CTCursor(ctx, domain)
		if err != nil {
			return nil, storeFailure(false)
		}
		cursors[domain] = cursor
	}
	rows, err := c.db.CTIssuances(ctx, now)
	if err != nil {
		return nil, storeFailure(false)
	}
	collection, flag := c.evaluate(rows, cursors, now)
	if err := c.db.CTSettle(ctx, flag, now); err != nil {
		return nil, storeFailure(true)
	}
	return []result.Collection{collection}, nil
}

func storeFailure(write bool) error {
	code := "store_read_failed"
	if write {
		code = store.Unpersisted
	}
	return &runner.FailureError{Code: result.Reason(code), Source: sourceStore}
}

// poll reads each domain's new issuances, unless a rate limit or the
// domain's own Retry-After still holds. A rate limit stops the pass; the
// feed dimension fails once it outlasts the staleness bound.
func (c *Check) poll(ctx context.Context, clock func() time.Time) error {
	start := clock()
	if start.Before(c.blockedUntil) {
		return nil
	}
	token, loaded := "", false
	for _, domain := range c.domains {
		if start.Before(c.nextRequest[domain]) {
			continue
		}
		if !loaded {
			var err error
			if token, err = readToken(c.tokenFile); err != nil {
				return &runner.FailureError{Code: runner.Code(err), Source: sourceAPI}
			}
			loaded = true
		}
		if err := c.pollDomain(ctx, clock, domain, token); err != nil {
			return err
		}
		if c.limited {
			return nil
		}
	}
	return nil
}

// pollDomain pages from the stored cursor. Each page and its cursor commit
// together, so a restart neither skips nor re-alerts.
func (c *Check) pollDomain(
	ctx context.Context, clock func() time.Time, domain, token string,
) error {
	cursor, err := c.db.CTCursor(ctx, domain)
	if err != nil {
		return storeFailure(false)
	}
	c.nextRequest[domain] = clock().Add(minRequestSpacing)
	after := cursor.After
	for range c.maxPages {
		reply, err := c.fetch(ctx, domain, after, token)
		if err != nil {
			return &runner.FailureError{Code: runner.Code(err), Source: sourceAPI}
		}
		now := clock()
		if reply.limited {
			c.limited = true
			c.blockedUntil = now.Add(cmp.Or(reply.retryAfter, limitBackoff))
			return nil
		}
		c.limited = false
		if len(reply.issuances) == 0 {
			if err := c.db.CTSynced(ctx, domain, now); err != nil {
				return storeFailure(true)
			}
			if wait := now.Add(reply.retryAfter); wait.After(c.nextRequest[domain]) {
				c.nextRequest[domain] = wait
			}
			return nil
		}
		// Expired certificates can never be used, so they are not tracked.
		kept := make([]store.CTIssuance, 0, len(reply.issuances))
		for _, issuance := range reply.issuances {
			if issuance.NotAfter.After(now) {
				issuance.Domain = domain
				kept = append(kept, issuance)
			}
		}
		if err := c.db.CTRecordPage(ctx, domain, kept, reply.last, now); err != nil {
			return storeFailure(true)
		}
		after = reply.last
	}
	// The page budget ran out before the end of the feed; the next poll
	// continues from the stored cursor.
	return nil
}

type tally struct {
	tracked, pending, acknowledged, knownKey, cloudflare int
}

// evaluate classifies every tracked issuance and returns the issuances that
// start failing now. An issuance is accounted for when cert-manager holds or
// held its key, or when Cloudflare's edge plausibly issued it. An unknown
// key waits out the grace period first, since Cert Spotter can list the
// precertificate before the certificates check has seen the new request.
// Once failing, an issuance stays failing until it expires or is acknowledged.
func (c *Check) evaluate(
	rows []store.CTIssuance, cursors map[string]store.CTCursor, now time.Time,
) (result.Collection, []string) {
	collection := result.Collection{Route: Route, Check: Route, Dimensions: dimensions}
	var counts tally
	var flag []string
	for _, row := range rows {
		if !c.domainSet[row.Domain] {
			continue
		}
		counts.tracked++
		if c.acknowledged[row.CertSHA256] {
			counts.acknowledged++
			continue
		}
		if row.FlaggedAt.IsZero() {
			switch {
			case row.KnownKey:
				counts.knownKey++
				continue
			case c.cloudflare(row):
				counts.cloudflare++
				continue
			case now.Sub(row.DiscoveredAt) < c.grace:
				counts.pending++
				continue
			}
			flag = append(flag, row.CertSHA256)
			row.FlaggedAt = now
		}
		collection.Items = append(collection.Items, c.finding(row))
	}
	feed, domains := c.feed(cursors, now)
	collection.Results = map[string]string{"feed": feed}
	collection.Values = map[string]any{
		"domains":      domains,
		"tracked":      counts.tracked,
		"pending":      counts.pending,
		"acknowledged": counts.acknowledged,
		"knownKey":     counts.knownKey,
		"cloudflare":   counts.cloudflare,
	}
	if now.Before(c.blockedUntil) {
		collection.Values["rateLimitedUntil"] = c.blockedUntil.UTC()
	}
	return collection, flag
}

// feed fails when a domain's last complete poll is older than the staleness
// bound, naming a rate limit when the latest request was refused for one.
func (c *Check) feed(cursors map[string]store.CTCursor, now time.Time) (string, map[string]any) {
	verdict := result.OK
	values := make(map[string]any, len(c.domains))
	for _, domain := range c.domains {
		cursor := cursors[domain]
		value := map[string]any{}
		since, code := cursor.SyncedAt, "stale"
		if since.IsZero() {
			// Never synced: measure from the first stored page, or from
			// this process's first poll.
			since, code = c.started, "not_synced"
			if !cursor.CreatedAt.IsZero() && cursor.CreatedAt.Before(since) {
				since = cursor.CreatedAt
			}
		} else {
			value["syncedAt"] = since.UTC()
		}
		age := now.Sub(since)
		value["syncAgeSeconds"] = int64(age.Seconds())
		values[domain] = value
		if age <= c.maxStale || verdict != result.OK {
			continue
		}
		if c.limited {
			code = "rate_limited"
		}
		verdict = result.Reason(
			code,
			result.Host(domain),
			result.Labeled("age", result.Dur(age.Seconds())),
			result.Labeled("max", result.Dur(c.maxStale.Seconds())),
		)
	}
	return verdict, values
}

// cloudflare reports whether a configured edge issuer issued the certificate
// for names that are all inside the proxied set. A forged certificate from
// one of those issuers for a proxied name is indistinguishable from the edge's.
func (c *Check) cloudflare(row store.CTIssuance) bool {
	return c.issuers[strings.ToLower(row.Issuer)] && len(row.DNSNames) != 0 &&
		len(c.unproxied(row.DNSNames)) == 0
}

func (c *Check) unproxied(names []string) []string {
	var out []string
	for _, name := range names {
		if !c.proxied(name) {
			out = append(out, name)
		}
	}
	return out
}

// proxied matches a name against the patterns: an exact name, or "*.zone"
// for exactly one valid DNS label under zone. A wildcard name only matches
// the same wildcard pattern.
func (c *Check) proxied(name string) bool {
	for _, pattern := range c.patterns {
		if name == pattern {
			return true
		}
		zone, wildcard := strings.CutPrefix(pattern, "*")
		if !wildcard {
			continue
		}
		label, under := strings.CutSuffix(name, zone)
		if under && dnsLabel.MatchString(label) {
			return true
		}
	}
	return false
}

func (c *Check) finding(row store.CTIssuance) result.Item {
	results := map[string]string{
		"key":           result.Reason("unknown_key"),
		issuerDimension: result.OK,
		"names":         result.OK,
	}
	if row.KnownKey {
		// The cert-manager key turned up after the issuance had already failed.
		results["key"] = result.Reason("matched_after_grace")
	}
	issuer := cmp.Or(result.DisplayName(row.Issuer), "unknown")
	if !c.issuers[strings.ToLower(row.Issuer)] {
		results[issuerDimension] = result.Reason("unexpected_issuer", result.Display(issuer))
	}
	switch outside := c.unproxied(row.DNSNames); {
	case len(row.DNSNames) == 0:
		results["names"] = result.Reason("no_names")
	case len(outside) == 1:
		results["names"] = result.Reason("unproxied_name", result.Host(outside[0]))
	case len(outside) > 1:
		results["names"] = result.Reason(
			"unproxied_name",
			result.Host(outside[0]),
			result.Labeled("more", result.Int(int64(len(outside)-1))),
		)
	}
	names := make([]string, 0, min(len(row.DNSNames), maxListedNames))
	for _, name := range row.DNSNames[:min(len(row.DNSNames), maxListedNames)] {
		names = append(names, result.HostName(name))
	}
	return result.Item{
		Target:  row.CertSHA256,
		Results: result.Set(dimensions, results),
		Values: map[string]any{
			"domain":       row.Domain,
			"issuanceID":   row.ID,
			"pubkeySHA256": row.PubkeySHA256,
			"issuer":       issuer,
			"dnsNames":     names,
			"dnsNameCount": len(row.DNSNames),
			"notBefore":    row.NotBefore.UTC(),
			"notAfter":     row.NotAfter.UTC(),
			"discoveredAt": row.DiscoveredAt.UTC(),
			"failingSince": row.FlaggedAt.UTC(),
		},
	}
}
