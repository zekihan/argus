package probe

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/textproto"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/zekihan/argus/internal/result"
)

const (
	schemeHTTPS = "https"
	dimAuth     = "auth"
	dimStatus   = "status"
	dimBody     = "body"
	noRedirect  = "none"
	follow      = "follow"
	okBearer    = "Bearer "
)

type HTTPConfig struct {
	TLSOptions

	UserAgent          string
	URL                string
	Method             string
	RequestBody        string
	Headers            http.Header
	Redirects          string
	IPFamily           string
	ConnectTo          string
	Identity           *IdentityFiles
	OAuth2             *OAuth2Client
	ServiceAccount     *ServiceAccountConfig
	Status             []int
	Body               []BodyAssertion
	NonJSON            string // Empty or "allow".
	MaxLatencyMs       int
	ClientCertRequired bool
	Control            string // Pairing is validated by the inventory and wired by the dependency engine.
}

type httpProbe struct {
	config   HTTPConfig
	url      *url.URL
	body     []bodyAssertion
	resolver Resolver
	dialer   Dialer
	target   *tcpProbe
}

func NewHTTP(config HTTPConfig, resolver Resolver, dialer Dialer) (Probe, error) {
	settings, err := normalizeHTTP(config)
	if err != nil {
		return nil, err
	}
	probe, err := newHTTPProbe(settings, resolver, dialer)
	if err != nil {
		return nil, err
	}
	return probe.run, nil
}

func normalizeHTTP(config HTTPConfig) (HTTPConfig, error) {
	if config.Method == "" {
		config.Method = http.MethodGet
	}
	switch config.Method {
	case http.MethodGet, http.MethodHead, http.MethodPost:
	default:
		return HTTPConfig{}, errors.New("invalid HTTP probe method")
	}
	if config.RequestBody != "" && config.Method != http.MethodPost {
		return HTTPConfig{}, errors.New("HTTP probe body requires POST")
	}
	if config.Redirects != "" && config.Redirects != noRedirect && config.Redirects != follow {
		return HTTPConfig{}, errors.New("invalid HTTP redirect mode")
	}
	if config.NonJSON != "" && config.NonJSON != "allow" {
		return HTTPConfig{}, errors.New("invalid HTTP nonJSON mode")
	}
	if err := validateHTTPAuth(config); err != nil {
		return HTTPConfig{}, err
	}
	if err := validateHTTPExpectations(config); err != nil {
		return HTTPConfig{}, err
	}
	headers, err := validatedHeaders(
		config.Headers,
		config.OAuth2 != nil || config.ServiceAccount != nil,
	)
	if err != nil {
		return HTTPConfig{}, err
	}
	config.Headers = headers
	config.Status = slices.Clone(config.Status)
	return config, nil
}

func validateHTTPExpectations(config HTTPConfig) error {
	if !validDays(config.CertMinDays) || !validLatencyLimit(config.MaxLatencyMs) {
		return errors.New("invalid HTTP threshold")
	}
	for _, status := range config.Status {
		if status < 100 || status > 599 {
			return errors.New("invalid HTTP expected status")
		}
	}
	return nil
}

func validateHTTPAuth(config HTTPConfig) error {
	hasAuth := config.OAuth2 != nil || config.ServiceAccount != nil
	if config.OAuth2 != nil && config.ServiceAccount != nil ||
		hasAuth && config.Redirects == follow {
		return errors.New("invalid HTTP authentication or redirects")
	}
	if config.OAuth2 != nil && !config.OAuth2.allows(config.URL) {
		return errors.New("OAuth target URL is not allowed")
	}
	if config.Identity != nil && (config.Identity.CertFile == "" || config.Identity.KeyFile == "") {
		return errors.New("client identity requires certificate and key files")
	}
	// A bearer token is bound to its URL's host: a different verified name would
	// hand it to any server that proves that name.
	if hasAuth && config.ServerName != "" && !sameHost(config.URL, config.ServerName) {
		return errors.New("authenticated probes can't override the server name")
	}
	return validateHTTPTrust(config, hasAuth)
}

func validateHTTPTrust(config HTTPConfig, hasAuth bool) error {
	if config.ServiceAccount != nil && (config.Identity != nil || config.ConnectTo != "" ||
		config.ServerName != "" || config.CAFile != "" || config.Method != http.MethodGet) {
		return errors.New("invalid service-account TLS or method override")
	}
	if config.ClientCertRequired &&
		(config.Identity != nil || hasAuth || config.Redirects == follow ||
			len(config.Status) != 0 || len(config.Body) != 0) {
		return errors.New("invalid client certificate refusal options")
	}
	return nil
}

func sameHost(rawURL, name string) bool {
	u, err := url.Parse(rawURL)
	return err == nil && strings.EqualFold(u.Hostname(), name)
}

func validatedHeaders(headers http.Header, hasAuth bool) (http.Header, error) {
	out := make(http.Header, len(headers))
	for key, values := range headers {
		field := textproto.CanonicalMIMEHeaderKey(key)
		switch field {
		case "Authorization":
			if hasAuth {
				return nil, errors.New("HTTP Authorization header conflicts with auth")
			}
		case "Proxy-Authorization",
			"Host",
			"Content-Length",
			"Transfer-Encoding":
			return nil, errors.New("HTTP header is reserved")
		}
		if field == "" || !headerName(field) {
			return nil, errors.New("invalid HTTP header name")
		}
		for _, value := range values {
			if !headerValue(value) {
				return nil, errors.New("invalid HTTP header value")
			}
			out.Add(field, value)
		}
	}
	return out, nil
}

func setUserAgent(req *http.Request, userAgent string) {
	if userAgent != "" {
		req.Header.Set("User-Agent", userAgent)
	}
}

func headerName(field string) bool {
	for _, c := range field {
		if !strings.ContainsRune(
			"abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789!#$%&'*+-.^`_|~",
			c,
		) {
			return false
		}
	}
	return true
}

func headerValue(value string) bool {
	for i := range len(value) {
		b := value[i]
		if b < ' ' && b != '\t' || b == 127 {
			return false
		}
	}
	return true
}

// requiresTLS reports whether an option only an HTTPS URL can honor is set.
func (config HTTPConfig) requiresTLS() bool {
	return config.OAuth2 != nil || config.ServiceAccount != nil || config.Identity != nil ||
		config.ClientCertRequired || config.CAFile != "" || config.ServerName != "" ||
		config.CertMinDays > 0 || config.KeyExchange != "" || config.CertificateKey != ""
}

func newHTTPProbe(config HTTPConfig, resolver Resolver, dialer Dialer) (*httpProbe, error) {
	u, err := httpURL(config.URL, config.requiresTLS())
	if err != nil {
		return nil, err
	}
	body, err := compileBody(config.Body)
	if err != nil {
		return nil, err
	}
	address := urlAddress(u)
	if config.ServiceAccount != nil {
		match, err := serviceAccountTarget(u, *config.ServiceAccount)
		if err != nil {
			return nil, err
		}
		address, config.ServerName = match.Dial, match.SAN
		account := *config.ServiceAccount
		config.ServiceAccount = &account
		config.CAFile = account.CAFile
	}
	target, err := networkTarget(address, config.IPFamily, config.ConnectTo, resolver, dialer)
	if err != nil {
		return nil, err
	}
	if config.Identity != nil {
		identity := *config.Identity
		config.Identity = &identity
	}
	return &httpProbe{
		config,
		u,
		body,
		target.resolver,
		target.dialer,
		target,
	}, nil
}

func httpURL(raw string, requireTLS bool) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Fragment != "" ||
		u.Scheme != schemeHTTPS && (u.Scheme != "http" || requireTLS) ||
		u.Opaque != "" || strings.Contains(raw, "#") {
		return nil, errors.New("invalid HTTP probe URL")
	}
	if u.Port() != "" {
		if _, err := newTCPProbe(TCPConfig{Address: urlAddress(u)}); err != nil {
			return nil, errors.New("invalid HTTP probe port")
		}
	}
	return u, nil
}

func origin(u *url.URL) string { return u.Scheme + "://" + u.Host }

func urlAddress(u *url.URL) string {
	port := u.Port()
	if port == "" {
		port = "80"
		if u.Scheme == schemeHTTPS {
			port = "443"
		}
	}
	return net.JoinHostPort(u.Hostname(), port)
}

func sameOrigin(a, b *url.URL) bool {
	return a.Scheme == b.Scheme && strings.EqualFold(urlAddress(a), urlAddress(b))
}

func (p *httpProbe) run(ctx context.Context, attempt Attempt) map[string]string {
	values := dimensions(
		dimResolve,
		dimConnect,
		dimTLS,
		dimCertificate,
		dimAuth,
		dimStatus,
		dimBody,
		dimLatency,
	)
	if p.config.ClientCertRequired {
		p.refusal(ctx, attempt, values)
		return values
	}
	token, reason := p.credentials(ctx, attempt)
	if reason != "" {
		values[dimAuth] = reason
		return values
	}
	identity, err := loadIdentity(p.config.Identity)
	if err != nil {
		values[dimAuth] = "identity_unavailable"
		return values
	}
	p.sample(ctx, attempt, values, token, identity)
	return values
}

func (p *httpProbe) credentials(ctx context.Context, attempt Attempt) (string, string) {
	if p.config.OAuth2 != nil {
		return p.config.OAuth2.token(ctx, attempt, p.config.URL)
	}
	if p.config.ServiceAccount == nil {
		return "", ""
	}
	token, err := readCredential(p.config.ServiceAccount.TokenFile)
	if err != nil || !validBearer(token) {
		return "", "credentials_unavailable"
	}
	return token, ""
}

func loadIdentity(files *IdentityFiles) (*tls.Certificate, error) {
	if files == nil {
		return nil, nil //nolint:nilnil // An identity is optional.
	}
	identity, err := tls.LoadX509KeyPair(files.CertFile, files.KeyFile)
	if err != nil {
		return nil, err
	}
	return &identity, nil
}

type httpHop struct {
	url    *url.URL
	method string
	body   string
}

func (p *httpProbe) sample(
	ctx context.Context,
	attempt Attempt,
	values map[string]string,
	token string,
	identity *tls.Certificate,
) {
	hop := httpHop{p.url, p.config.Method, p.config.RequestBody}
	for redirects := 0; ; redirects++ {
		onOrigin := sameOrigin(hop.url, p.url)
		req, err := http.NewRequestWithContext(
			ctx,
			hop.method,
			hop.url.String(),
			strings.NewReader(hop.body),
		)
		if err != nil {
			values[dimStatus] = codeInvalid
			return
		}
		if onOrigin {
			req.Header = p.config.Headers.Clone()
			if token != "" {
				req.Header.Set("Authorization", okBearer+token)
			}
		}
		resp, closeConn := p.roundTrip(req, attempt, values, onOrigin, identity)
		if resp == nil {
			return
		}
		next := p.finishHop(ctx, attempt, values, resp, hop, token, redirects)
		_ = resp.Body.Close()
		closeConn()
		if next.url == nil {
			return
		}
		hop = next
	}
}

func (p *httpProbe) roundTrip(
	req *http.Request,
	attempt Attempt,
	values map[string]string,
	onOrigin bool,
	identity *tls.Certificate,
) (*http.Response, func()) {
	setUserAgent(req, p.config.UserAgent)
	target := p.target
	opts := p.config.TLSOptions
	if !onOrigin {
		var err error
		target, err = networkTarget(
			urlAddress(req.URL),
			p.config.IPFamily,
			"",
			p.resolver,
			p.dialer,
		)
		if err != nil {
			values[dimConnect] = codeConnect
			return nil, nil
		}
		// The post-quantum expectations hold the probed origin, not a hop
		// it redirects to.
		opts.CAFile, opts.ServerName = "", ""
		opts.KeyExchange, opts.CertificateKey = "", ""
	}
	if opts.ServerName == "" {
		opts.ServerName = req.URL.Hostname()
	}
	ctx := req.Context()
	conn, err := openTarget(ctx, attempt, target, values)
	if err != nil {
		return nil, nil
	}
	stop, err := bindConn(ctx, conn)
	if err != nil {
		values[dimConnect] = failureCode(ctx, err, codeConnect)
		_ = conn.Close()
		return nil, nil
	}
	wire := conn
	closeConn := func() {
		stop()
		_ = conn.Close()
	}
	if req.URL.Scheme == schemeHTTPS {
		trust, err := tlsTrust(opts, identity, p.config.ServiceAccount != nil)
		if err != nil {
			values[dimTLS] = "ca_unavailable"
			closeConn()
			return nil, nil
		}
		trust.NextProtos = []string{"h2", "http/1.1"}
		wire, err = handshake(ctx, conn, trust, attempt, opts, values)
		if err != nil {
			closeConn()
			return nil, nil
		}
	}
	transport := singleConnection(wire)
	start := attempt.now()
	resp, err := transport.RoundTrip(req)
	attempt.recordPhase(phaseResponse, start)
	if err != nil {
		values[dimStatus] = failureCode(ctx, err, "request_failed")
		closeConn()
		return nil, nil
	}
	return resp, closeConn
}

func singleConnection(conn net.Conn) *http.Transport {
	var used atomic.Bool
	dial := func(context.Context, string, string) (net.Conn, error) {
		if used.Swap(true) {
			return nil, errors.New("probe connection already used")
		}
		return conn, nil
	}
	return &http.Transport{
		DialContext: dial, DialTLSContext: dial, DisableKeepAlives: true, ForceAttemptHTTP2: true,
	}
}

func (p *httpProbe) finishHop(
	ctx context.Context, attempt Attempt, values map[string]string, resp *http.Response,
	hop httpHop, token string, redirects int,
) httpHop {
	if p.canRedirect() && redirectStatus(resp.StatusCode) && resp.Header.Get("Location") != "" {
		next, code := p.redirect(hop, resp, redirects)
		if code != "" {
			values[dimStatus] = code
		}
		return next
	}
	if token != "" || p.config.Identity != nil {
		values[dimAuth] = result.OK
		switch resp.StatusCode {
		case http.StatusUnauthorized:
			values[dimAuth] = unauthorized
			if p.config.OAuth2 != nil {
				p.config.OAuth2.drop(token)
			}
		case http.StatusForbidden:
			values[dimAuth] = "forbidden"
		}
	}
	values[dimStatus] = p.status(resp.StatusCode)
	if values[dimAuth] != result.NA && values[dimStatus] == result.OK {
		// Negative authorization probes can explicitly expect 401 or 403.
		values[dimAuth] = result.OK
	}
	if len(p.body) != 0 {
		start := attempt.now()
		body, code := readBody(ctx, resp.Body)
		attempt.recordPhase(phaseResponse, start)
		if code == result.OK {
			code = checkBody(body, p.body, p.config.NonJSON == "allow", attempt.now())
		}
		values[dimBody] = code
	}
	latency(attempt, p.config.MaxLatencyMs, values)
	return httpHop{}
}

func (p *httpProbe) canRedirect() bool {
	return p.config.Redirects != noRedirect && p.config.OAuth2 == nil &&
		p.config.ServiceAccount == nil
}

func redirectStatus(status int) bool {
	switch status {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther,
		http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		return true
	default:
		return false
	}
}

func (p *httpProbe) redirect(hop httpHop, resp *http.Response, redirects int) (httpHop, string) {
	if redirects >= 10 {
		return httpHop{}, "too_many_redirects"
	}
	target, err := hop.url.Parse(resp.Header.Get("Location"))
	if err != nil {
		return httpHop{}, "invalid_redirect"
	}
	target.Fragment, target.RawFragment = "", "" // Fragments never go to the server.
	if _, err := httpURL(target.String(), false); err != nil {
		return httpHop{}, "invalid_redirect"
	}
	if p.config.Identity != nil && !sameOrigin(target, p.url) {
		return httpHop{}, "redirect_off_origin"
	}
	hop.url = target
	if resp.StatusCode != http.StatusTemporaryRedirect &&
		resp.StatusCode != http.StatusPermanentRedirect &&
		hop.method == http.MethodPost {
		hop.method, hop.body = http.MethodGet, ""
	}
	return hop, ""
}

func (p *httpProbe) status(status int) string {
	if len(p.config.Status) == 0 && status >= 200 && status < 300 ||
		slices.Contains(p.config.Status, status) {
		return result.OK
	}
	return result.Reason("unexpected_status", result.Int(int64(status)))
}
