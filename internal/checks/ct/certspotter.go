package ct

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/zekihan/argus/internal/runner"
	"github.com/zekihan/argus/internal/store"
)

const (
	apiHost       = "api.certspotter.com"
	issuancesPath = "/v1/issuances"
	maxResponse   = 8 * 1024 * 1024
	maxErrorBody  = 64 * 1024
	maxIDLength   = 64
	tokenBudget   = 4096

	apiError        = "api_error"
	apiUnreachable  = "api_unreachable"
	invalidResponse = "invalid_response"
	unauthorized    = "unauthorized"
	sourceAPI       = "certspotter"
)

var (
	hex64        = regexp.MustCompile(`^[0-9a-f]{64}$`)
	issuanceID   = regexp.MustCompile(`^[0-9A-Za-z_-]+$`)
	tokenPattern = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
)

// apiIssuance is the part of a Cert Spotter v1 issuance the check reads.
// Unknown fields are ignored so the API can add fields.
type apiIssuance struct {
	ID           string    `json:"id"`
	CertSHA256   string    `json:"cert_sha256"`
	PubkeySHA256 string    `json:"pubkey_sha256"`
	DNSNames     *[]string `json:"dns_names"`
	Issuer       *struct {
		FriendlyName string `json:"friendly_name"`
	} `json:"issuer"`
	NotBefore string `json:"not_before"`
	NotAfter  string `json:"not_after"`
}

// page is one Cert Spotter response.
type page struct {
	issuances []store.CTIssuance
	// The id of the last issuance: the cursor for the next page.
	last string
	// A rate-limited request sets limited. The server's requested wait is
	// retryAfter, zero when it gave none.
	limited    bool
	retryAfter time.Duration
}

func refuseRedirects(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

func issuancesURL(domain, after string) string {
	query := url.Values{
		"domain":             {domain},
		"include_subdomains": {"true"},
		"expand":             {"dns_names", issuerDimension},
	}
	if after != "" {
		query.Set("after", after)
	}
	return (&url.URL{
		Scheme: "https", Host: apiHost, Path: issuancesPath, RawQuery: query.Encode(),
	}).String()
}

// fetch requests one page. Only fixed codes leave this function: response
// bodies, error messages and transport errors never do.
func (c *Check) fetch(ctx context.Context, domain, after, token string) (page, error) {
	req, err := http.NewRequestWithContext(
		ctx, http.MethodGet, issuancesURL(domain, after), http.NoBody,
	)
	if err != nil {
		return page{}, runner.Fail(apiError)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "argus")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := c.client.Do(req)
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return page{}, context.DeadlineExceeded
	case err != nil:
		return page{}, runner.Fail(apiUnreachable)
	}
	defer func() { _ = resp.Body.Close() }()
	retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
	if resp.StatusCode != http.StatusOK {
		return refused(resp, retryAfter)
	}
	var reply []apiIssuance
	if err := decode(resp.Body, maxResponse, &reply); err != nil {
		return page{}, err
	}
	out := page{retryAfter: retryAfter}
	for _, raw := range reply {
		issuance, ok := raw.validate()
		if !ok {
			return page{}, runner.Fail(invalidResponse)
		}
		out.issuances = append(out.issuances, issuance)
		out.last = raw.ID
	}
	return out, nil
}

// refused maps a non-200 response to a rate limit or a fixed failure code.
// The error body is read only for its documented code field.
func refused(resp *http.Response, retryAfter time.Duration) (page, error) {
	var problem struct {
		Code string `json:"code"`
	}
	if err := decode(resp.Body, maxErrorBody, &problem); errors.Is(
		err,
		context.DeadlineExceeded,
	) {
		return page{}, err
	}
	switch {
	case resp.StatusCode == http.StatusTooManyRequests || problem.Code == "rate_limited":
		return page{limited: true, retryAfter: retryAfter}, nil
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return page{}, runner.Fail(unauthorized)
	default:
		return page{}, runner.Fail(apiError)
	}
}

func decode(r io.Reader, limit int64, value any) error {
	body, err := io.ReadAll(io.LimitReader(r, limit+1))
	if errors.Is(err, context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	if err != nil || int64(len(body)) > limit || json.Unmarshal(body, value) != nil {
		return runner.Fail(invalidResponse)
	}
	return nil
}

// validate checks every field the evaluation relies on. A malformed issuance
// fails the page closed instead of being skipped.
func (a apiIssuance) validate() (store.CTIssuance, bool) {
	notBefore, beforeErr := time.Parse(time.RFC3339, a.NotBefore)
	notAfter, afterErr := time.Parse(time.RFC3339, a.NotAfter)
	if len(a.ID) > maxIDLength || !issuanceID.MatchString(a.ID) ||
		!hex64.MatchString(a.CertSHA256) || !hex64.MatchString(a.PubkeySHA256) ||
		a.DNSNames == nil || a.Issuer == nil || beforeErr != nil || afterErr != nil {
		return store.CTIssuance{}, false
	}
	names := make([]string, 0, len(*a.DNSNames))
	for _, name := range *a.DNSNames {
		names = append(names, strings.TrimSuffix(strings.ToLower(name), "."))
	}
	return store.CTIssuance{
		CertSHA256:   a.CertSHA256,
		ID:           a.ID,
		PubkeySHA256: a.PubkeySHA256,
		Issuer:       a.Issuer.FriendlyName,
		DNSNames:     names,
		NotBefore:    notBefore.UTC(),
		NotAfter:     notAfter.UTC(),
	}, true
}

// parseRetryAfter reads delay-seconds or an HTTP date. Zero means none.
func parseRetryAfter(value string, now time.Time) time.Duration {
	if value == "" {
		return 0
	}
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil {
		seconds = min(max(seconds, 0), int64(maxRetryAfter/time.Second))
		return time.Duration(seconds) * time.Second
	}
	if at, err := http.ParseTime(value); err == nil && at.After(now) {
		return min(at.Sub(now), maxRetryAfter)
	}
	return 0
}

// readToken returns the configured API token. An unreadable or malformed
// file fails the collection rather than silently polling unauthenticated.
func readToken(path string) (string, error) {
	if path == "" {
		return "", nil
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return "", runner.Fail("token_unavailable")
	}
	f, err := os.Open(path)
	if err != nil {
		return "", runner.Fail("token_unavailable")
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, tokenBudget+1))
	token := strings.TrimSpace(string(data))
	if err != nil || len(data) > tokenBudget || !tokenPattern.MatchString(token) {
		return "", runner.Fail("token_unavailable")
	}
	return token, nil
}
