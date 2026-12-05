package config

import (
	"errors"
	"fmt"
	"strings"
)

const (
	checkCT = "ct"

	// CTMinIntervalSeconds keeps unauthenticated Cert Spotter use inside its
	// hourly full-domain query budget.
	CTMinIntervalSeconds = 900
	maxCTDomains         = 20
	maxCTPatterns        = 1000
	maxCTIssuerNames     = 100
	maxCTIssuerName      = 64
)

// CT watches Certificate Transparency for certificates of the configured
// domains that Argus cannot attribute to cert-manager or Cloudflare.
type CT struct {
	Schedule
	AlertSettings

	Domains               []string `json:"domains"`
	APITokenFile          string   `json:"apiTokenFile,omitempty"`
	RequestTimeoutSeconds int      `json:"requestTimeoutSeconds,omitempty"`
	MaxPagesPerPoll       int      `json:"maxPagesPerPoll,omitempty"`
	KeyGraceSeconds       int      `json:"keyGraceSeconds,omitempty"`
	MaxStalenessSeconds   int      `json:"maxStalenessSeconds,omitempty"`
	CloudflareIssuers     []string `json:"cloudflareIssuers,omitempty"`
	CloudflareNames       []string `json:"cloudflareNames,omitempty"`
	Acknowledged          []string `json:"acknowledged,omitempty"`
}

func (x *CT) applyDefaults(c *Config) {
	x.IntervalSeconds = orDefault(x.IntervalSeconds, CTMinIntervalSeconds)
	x.CollectionTimeoutSeconds = orDefault(x.CollectionTimeoutSeconds, 180)
	x.RequestTimeoutSeconds = orDefault(x.RequestTimeoutSeconds, 30)
	x.MaxPagesPerPoll = orDefault(x.MaxPagesPerPoll, 5)
	x.KeyGraceSeconds = orDefault(x.KeyGraceSeconds, 3*3600)
	x.MaxStalenessSeconds = orDefault(x.MaxStalenessSeconds, 4*3600)
	interval, timeout, _ := c.Timing(x.Schedule)
	if x.MaxSampleAgeSeconds == 0 && interval > 0 && interval <= maxSeconds &&
		timeout > 0 && timeout <= maxSeconds {
		x.MaxSampleAgeSeconds = min(maxSeconds, max(3*interval, interval+2*timeout+1))
	}
}

func (x *CT) validate() error {
	if err := timing("", x.IntervalSeconds, x.CollectionTimeoutSeconds,
		x.MaxSampleAgeSeconds, x.RequestTimeoutSeconds); err != nil {
		return err
	}
	if x.IntervalSeconds < CTMinIntervalSeconds {
		return errors.New("intervalSeconds must be at least 900")
	}
	if x.RequestTimeoutSeconds >= x.CollectionTimeoutSeconds ||
		x.CollectionTimeoutSeconds >= x.IntervalSeconds {
		return errors.New(
			"requestTimeoutSeconds must be less than collectionTimeoutSeconds, which must be less than intervalSeconds",
		)
	}
	if x.MaxPagesPerPoll < 1 || x.MaxPagesPerPoll > 100 {
		return errors.New("maxPagesPerPoll must be between 1 and 100")
	}
	if err := seconds("keyGraceSeconds", x.KeyGraceSeconds, true); err != nil {
		return err
	}
	if err := seconds("maxStalenessSeconds", x.MaxStalenessSeconds, true); err != nil {
		return err
	}
	if x.MaxStalenessSeconds < x.IntervalSeconds {
		return errors.New("maxStalenessSeconds must be at least intervalSeconds")
	}
	if x.APITokenFile != "" && !upstreamFile(x.APITokenFile) {
		return errors.New("apiTokenFile must be an absolute file path")
	}
	return x.validateLists()
}

func (x *CT) validateLists() error {
	if len(x.Domains) == 0 || len(x.Domains) > maxCTDomains {
		return errors.New("domains must list 1 to 20 domains")
	}
	if err := uniqueNames("domains", x.Domains, true, ctDomain); err != nil {
		return err
	}
	if len(x.CloudflareNames) > maxCTPatterns {
		return errors.New("cloudflareNames exceeds 1000 entries")
	}
	if err := uniqueNames("cloudflareNames", x.CloudflareNames, false, ctPattern); err != nil {
		return err
	}
	if len(x.CloudflareIssuers) > maxCTIssuerNames {
		return errors.New("cloudflareIssuers exceeds 100 entries")
	}
	seen := map[string]bool{}
	for _, issuer := range x.CloudflareIssuers {
		folded := strings.ToLower(issuer)
		if !ctIssuer(issuer) || seen[folded] {
			return fmt.Errorf("invalid or duplicate cloudflareIssuers entry: %s", issuer)
		}
		seen[folded] = true
	}
	return uniqueNames("acknowledged", x.Acknowledged, false, hex64.MatchString)
}

// ctDomain accepts a lowercase registered domain or subdomain to search.
func ctDomain(name string) bool {
	return strings.Contains(name, ".") && name == strings.ToLower(name) &&
		!strings.HasSuffix(name, ".") && validHostName(name)
}

// ctPattern accepts a lowercase DNS name or a single-label wildcard.
func ctPattern(pattern string) bool {
	return ctDomain(strings.TrimPrefix(pattern, "*."))
}

// ctIssuer accepts a certificate authority's display name as Cert Spotter
// reports it, such as "Let's Encrypt".
func ctIssuer(name string) bool {
	if name == "" || len(name) > maxCTIssuerName || strings.TrimSpace(name) != name {
		return false
	}
	for _, r := range name {
		if r < 0x20 || r >= 0x7f {
			return false
		}
	}
	return true
}

// validateDependencies requires the store for the feed cursor and the
// certificates check, which records cert-manager's public keys.
func (x *CT) validateDependencies(c *Config) error {
	if c.Store == nil {
		return errors.New("checks.ct requires store")
	}
	if c.Checks.Certificates == nil {
		return errors.New("checks.ct requires checks.certificates to record cert-manager keys")
	}
	return nil
}
