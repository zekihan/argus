// Package doh checks a positive DNS answer over the configured HTTPS route.
package doh

import (
	"bytes"
	"context"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"time"

	"github.com/zekihan/argus/internal/config"
	"github.com/zekihan/argus/internal/dnsmsg"
	"github.com/zekihan/argus/internal/result"
)

type Check struct {
	config config.DoH
	client *http.Client
}

func New(c config.DoH) *Check {
	defaultTransport, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		defaultTransport = &http.Transport{}
	}
	transport := defaultTransport.Clone()
	transport.Proxy = nil
	// An existing connection can bypass DNS and keep reaching an old address.
	transport.DisableKeepAlives = true
	if c.DNSResolver != "" {
		resolver := &net.Resolver{
			PreferGo: true,
			Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, c.DNSResolver)
			},
		}
		transport.DialContext = (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second, Resolver: resolver}).DialContext
	}
	return &Check{
		c,
		&http.Client{
			Transport:     transport,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

// checkName is the DoH check route and name.
const checkName = "doh"

func (*Check) Name() string { return checkName }
func (*Check) Describe() []result.Collection {
	return []result.Collection{
		{Route: checkName, Check: checkName, Singleton: true, Dimensions: []string{"answer"}},
	}
}

func (c *Check) Collect(ctx context.Context, _ func() time.Time) ([]result.Collection, error) {
	verdict := "invalid_response"
	query := dnsmsg.Query(0, dnsmsg.A, c.config.Name)
	req, err := http.NewRequestWithContext(

		ctx,
		http.MethodPost,
		c.config.URL,
		bytes.NewReader(query),
	)
	if err == nil {
		req.Header.Set("Content-Type", "application/dns-message")
		req.Header.Set("Accept", "application/dns-message")
		if c.lookup(req, query) {
			verdict = result.OK
		}
	}
	return []result.Collection{
		{
			Route:      checkName,
			Check:      checkName,
			Singleton:  true,
			Dimensions: []string{"answer"},
			Results:    map[string]string{"answer": verdict},
		},
	}, nil
}

// lookup performs the DoH lookup and reports whether the answer is valid.
func (c *Check) lookup(req *http.Request, query []byte) bool {
	resp, e := c.client.Do(req)
	if e != nil {
		return false
	}
	defer func() { _ = resp.Body.Close() }()
	media, _, mediaErr := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if mediaErr != nil {
		media = ""
	}
	body, e := io.ReadAll(io.LimitReader(resp.Body, 65536))
	return e == nil && len(body) <= 65535 && resp.StatusCode == http.StatusOK &&
		media == "application/dns-message" &&
		valid(body, query, c.config.Name, c.config.ExpectedIPv4)
}

func valid(body, query []byte, name, expected string) bool {
	ip, ok := netip.AddrFromSlice(net.ParseIP(expected).To4())
	return ok && dnsmsg.MatchesDoHA(body, query, name, ip)
}
