package probe

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/zekihan/argus/internal/result"
)

const (
	tokenUnavailable = "token_unavailable" //nolint:gosec // Fixed reason code.
	unauthorized     = "unauthorized"
)

type IdentityFiles struct {
	CertFile string `json:"certFile,omitempty"`
	KeyFile  string `json:"keyFile,omitempty"`
}

type OAuth2Config struct {
	TokenURL         string   `json:"tokenURL,omitempty"`
	ClientIDFile     string   `json:"clientIDFile,omitempty"`
	ClientSecretFile string   `json:"clientSecretFile,omitempty"`
	Scopes           []string `json:"scopes,omitempty"`
	AllowedURLs      []string `json:"allowedURLs,omitempty"`
	CAFile           string   `json:"caFile,omitempty"`
	UserAgent        string   `json:"-"`
}

// OAuth2Client shares one cached token across probes configured with this client.
type OAuth2Client struct {
	config  OAuth2Config
	refresh chan struct{}
	mu      sync.Mutex
	cache   oauthToken
}

type oauthToken struct {
	value   string
	id      [32]byte
	secret  [32]byte
	expires time.Time
}

func NewOAuth2Client(config OAuth2Config) (*OAuth2Client, error) {
	if _, err := httpURL(config.TokenURL, true); err != nil {
		return nil, errors.New("invalid OAuth token URL")
	}
	if config.ClientIDFile == "" || config.ClientSecretFile == "" || len(config.AllowedURLs) == 0 {
		return nil, errors.New("OAuth client requires credential files and allowed URLs")
	}
	for _, target := range config.AllowedURLs {
		if _, err := httpURL(target, true); err != nil {
			return nil, errors.New("invalid OAuth allowed URL")
		}
	}
	config.AllowedURLs = slices.Clone(config.AllowedURLs)
	config.Scopes = slices.Clone(config.Scopes)
	return &OAuth2Client{config: config, refresh: make(chan struct{}, 1)}, nil
}

func (c *OAuth2Client) allows(target string) bool {
	return slices.Contains(c.config.AllowedURLs, target)
}

func (c *OAuth2Client) token(ctx context.Context, attempt Attempt, target string) (string, string) {
	if !c.allows(target) {
		return "", "auth_target_denied"
	}
	select {
	case c.refresh <- struct{}{}:
		defer func() { <-c.refresh }()
	case <-ctx.Done():
		return "", failureCode(ctx, ctx.Err(), tokenUnavailable)
	}
	id, idErr := readCredential(c.config.ClientIDFile)
	secret, secretErr := readCredential(c.config.ClientSecretFile)
	if idErr != nil || secretErr != nil {
		c.mu.Lock()
		c.cache = oauthToken{}
		c.mu.Unlock()
		return "", "credentials_unavailable"
	}
	idHash, secretHash := sha256.Sum256([]byte(id)), sha256.Sum256([]byte(secret))
	c.mu.Lock()
	cached := c.cache
	if cached.id == idHash && cached.secret == secretHash &&
		cached.expires.Sub(attempt.now()) > time.Minute {
		c.mu.Unlock()
		return cached.value, ""
	}
	c.cache = oauthToken{}
	c.mu.Unlock()

	value, expires, code := c.fetch(ctx, attempt, id, secret)
	if code == "" {
		c.mu.Lock()
		c.cache = oauthToken{value: value, expires: expires, id: idHash, secret: secretHash}
		c.mu.Unlock()
	}
	return value, code
}

func (c *OAuth2Client) drop(token string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cache.value == token {
		c.cache = oauthToken{}
	}
}

func (c *OAuth2Client) fetch(
	ctx context.Context, attempt Attempt, id, secret string,
) (string, time.Time, string) {
	trust, err := tlsTrust(TLSOptions{CAFile: c.config.CAFile}, nil, false)
	if err != nil {
		return "", time.Time{}, tokenUnavailable
	}
	form := url.Values{"grant_type": {"client_credentials"}}
	if len(c.config.Scopes) != 0 {
		form.Set("scope", strings.Join(c.config.Scopes, " "))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.config.TokenURL,
		strings.NewReader(form.Encode()))
	if err != nil {
		return "", time.Time{}, tokenUnavailable
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	setUserAgent(req, c.config.UserAgent)
	req.SetBasicAuth(url.QueryEscape(id), url.QueryEscape(secret))
	transport := &http.Transport{TLSClientConfig: trust, DisableKeepAlives: true}
	start := attempt.now()
	resp, err := transport.RoundTrip(req)
	if err != nil {
		return "", time.Time{}, failureCode(ctx, err, tokenUnavailable)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", time.Time{}, "token_rejected"
	}
	body, code := readBody(ctx, resp.Body)
	if code == reasonTimeout {
		return "", time.Time{}, reasonTimeout
	}
	if code != result.OK {
		return "", time.Time{}, tokenUnavailable
	}
	var token struct {
		AccessToken string `json:"access_token"`
		TokenType   string `json:"token_type"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &token); err != nil || !validBearer(token.AccessToken) ||
		!strings.EqualFold(token.TokenType, "Bearer") ||
		token.ExpiresIn <= 0 || token.ExpiresIn > int64((1<<63-1)/time.Second) {
		return "", time.Time{}, "invalid_token_response"
	}
	expiry := start.Add(time.Duration(token.ExpiresIn) * time.Second)
	if !expiry.After(attempt.now()) {
		return "", time.Time{}, "invalid_token_response"
	}
	return token.AccessToken, expiry, ""
}

func readCredential(path string) (string, error) {
	const limit = 64 << 10
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	value := strings.TrimSpace(string(data))
	if err != nil || len(data) > limit || value == "" || strings.ContainsAny(value, "\x00\r\n") {
		return "", errors.New("invalid credential file")
	}
	return value, nil
}

func validBearer(value string) bool {
	if value == "" {
		return false
	}
	for _, c := range value {
		if c <= ' ' || c >= 127 {
			return false
		}
	}
	return true
}

type ServiceAccountTarget struct {
	Origin string `json:"origin,omitempty"`
	Dial   string `json:"dial,omitempty"` // IP:port
	SAN    string `json:"san,omitempty"`
	Path   string `json:"path,omitempty"`
}

type ServiceAccountConfig struct {
	TokenFile string
	CAFile    string
	Targets   []ServiceAccountTarget
}

func serviceAccountTarget(u *url.URL, config ServiceAccountConfig) (ServiceAccountTarget, error) {
	if u.Scheme != schemeHTTPS || u.RawQuery != "" || u.ForceQuery ||
		u.EscapedPath() != "/readyz" ||
		config.TokenFile == "" ||
		config.CAFile == "" {
		return ServiceAccountTarget{}, errors.New("invalid service-account probe")
	}
	var match ServiceAccountTarget
	for _, target := range config.Targets {
		if target.Origin != origin(u) || target.Path != u.EscapedPath() {
			continue
		}
		if !validServiceAccountDial(target) || match.Dial != "" {
			return ServiceAccountTarget{}, errors.New("invalid service-account target")
		}
		match = target
	}
	if match.Dial == "" {
		return ServiceAccountTarget{}, errors.New("service-account target is not allowed")
	}
	return match, nil
}

func validServiceAccountDial(target ServiceAccountTarget) bool {
	host, _, err := net.SplitHostPort(target.Dial)
	return err == nil && literalHost(host) && target.SAN != ""
}
