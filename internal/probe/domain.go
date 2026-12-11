package probe

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"strings"
	"time"

	"github.com/zekihan/argus/internal/result"
)

const (
	dimExpiry      = "expiry"
	dimRegistry    = "registry_status"
	dimNameservers = "nameservers"
)

type DomainConfig struct {
	UserAgent   string
	Domain      string
	BaseURL     string // HTTPS registry base, e.g. https://rdap.verisign.com/com/v1/.
	CAFile      string
	IPFamily    string
	ConnectTo   string
	MinDays     int // Defaults to 14.
	Nameservers []string
}

type rdapDomain struct {
	LDHName string   `json:"ldhName"`
	Status  []string `json:"status"`
	Events  []struct {
		Action string `json:"eventAction"`
		Date   string `json:"eventDate"`
	} `json:"events"`
	Nameservers []struct {
		LDHName string `json:"ldhName"`
	} `json:"nameservers"`
}

func NewDomain(config DomainConfig, resolver Resolver, dialer Dialer) (Probe, error) {
	name := normalizedName(config.Domain)
	if !domainName(name) || !validDays(config.MinDays) || len(config.Nameservers) == 0 {
		return nil, errors.New("invalid domain probe options")
	}
	expected := make(map[string]struct{}, len(config.Nameservers))
	for _, ns := range config.Nameservers {
		name := normalizedName(ns)
		if !domainName(name) {
			return nil, errors.New("invalid expected domain nameserver")
		}
		expected[name] = struct{}{}
	}
	if config.MinDays == 0 {
		config.MinDays = 14
	}
	base, err := httpURL(config.BaseURL, true)
	if err != nil || base.RawQuery != "" || base.ForceQuery {
		return nil, errors.New("invalid RDAP registry base")
	}
	target := base.JoinPath("domain", name) //nolint:gosec // name is a validated LDH host name
	probe, err := newHTTPProbe(HTTPConfig{
		UserAgent: config.UserAgent,
		URL:       target.String(),
		IPFamily:  config.IPFamily,
		ConnectTo: config.ConnectTo,
		CAFile:    config.CAFile,
	}, resolver, dialer)
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context, attempt Attempt) map[string]string {
		values := dimensions(dimConnect, dimExpiry, dimRegistry, dimNameservers)
		info, code := domainLookup(ctx, attempt, probe, name)
		values[dimConnect] = code
		if code != result.OK {
			return values
		}
		values[dimExpiry] = info.expiry(attempt, config.MinDays)
		values[dimRegistry] = registryStatus(info.Status)
		values[dimNameservers] = info.checkNameservers(expected)
		return values
	}, nil
}

func domainLookup(
	ctx context.Context,
	attempt Attempt,
	probe *httpProbe,
	requested string,
) (rdapDomain, string) {
	values := dimensions(dimResolve, dimConnect, dimTLS, dimCertificate, dimStatus)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, probe.url.String(), http.NoBody)
	if err != nil {
		return rdapDomain{}, codeInvalid
	}
	req.Header.Set("Accept", "application/rdap+json")
	resp, closeConn := probe.roundTrip(req, attempt, values, true, nil)
	if resp == nil {
		for _, stage := range []string{dimResolve, dimConnect, dimTLS, dimStatus} {
			if !result.Healthy(values[stage]) {
				return rdapDomain{}, values[stage]
			}
		}
		return rdapDomain{}, codeConnect
	}
	defer closeConn()
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return rdapDomain{}, result.Reason("unexpected_status", result.Int(int64(resp.StatusCode)))
	}
	body, code := readBody(ctx, resp.Body)
	if code != result.OK {
		return rdapDomain{}, code
	}
	var info rdapDomain
	if err := json.Unmarshal(body, &info); err != nil {
		return rdapDomain{}, codeInvalid
	}
	if !strings.EqualFold(info.LDHName, requested) {
		return rdapDomain{}, "domain_mismatch"
	}
	return info, result.OK
}

func normalizedName(name string) string { return strings.ToLower(strings.TrimSuffix(name, ".")) }

func domainName(name string) bool {
	if len(name) > 253 || !strings.Contains(name, ".") {
		return false
	}
	for label := range strings.SplitSeq(name, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, c := range label {
			if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
				return false
			}
		}
	}
	return true
}

func (d rdapDomain) expiry(attempt Attempt, days int) string {
	var first time.Time
	for _, event := range d.Events {
		if event.Action != "expiration" {
			continue
		}
		expiry, err := time.Parse(time.RFC3339, event.Date)
		if err != nil {
			return codeMissing
		}
		if first.IsZero() || expiry.Before(first) {
			first = expiry
		}
	}
	if first.IsZero() {
		return codeMissing
	}
	if attempt.details != nil {
		attempt.details.DomainExpiry = first
	}
	remaining := first.Sub(attempt.now())
	if remaining < time.Duration(days)*day {
		return result.Reason("expires_soon", result.Days(remaining.Hours()/24))
	}
	return result.OK
}

func registryStatus(statuses []string) string {
	if len(statuses) == 0 {
		return codeMissing
	}
	for _, status := range statuses {
		switch status {
		case "client hold", "server hold", "redemption period", "pending delete", "inactive":
			return result.Reason("bad_status", result.Name(strings.ReplaceAll(status, " ", "-")))
		case "":
			return codeInvalid
		}
	}
	return result.OK
}

func (d rdapDomain) checkNameservers(expected map[string]struct{}) string {
	actual := make(map[string]struct{}, len(d.Nameservers))
	for _, ns := range d.Nameservers {
		name := normalizedName(ns.LDHName)
		if !domainName(name) {
			return codeInvalid
		}
		actual[name] = struct{}{}
	}
	if len(actual) == 0 {
		return codeMissing
	}
	if !maps.Equal(actual, expected) {
		return codeMismatch
	}
	return result.OK
}
