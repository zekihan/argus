package upstreams

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/zekihan/argus/internal/runner"
)

const (
	githubAPI       = "api.github.com"
	forgejoRepoPath = "/api/v1/repos/"
	maxResponse     = 2 * 1024 * 1024

	apiError        = "api_error"
	apiUnreachable  = "api_unreachable"
	invalidResponse = "invalid_response"
	rateLimited     = "rate_limited"
)

func redirectPolicy(req *http.Request, via []*http.Request) error {
	initial := via[0].URL
	if initial.Host == githubAPI || len(via) >= 10 || req.URL.Scheme != initial.Scheme ||
		req.URL.Host != initial.Host || req.URL.User != nil ||
		!strings.HasPrefix(req.URL.Path, forgejoRepoPath) {
		return http.ErrUseLastResponse
	}
	return nil
}

func (c *Check) do(req *http.Request) (*http.Response, error) {
	req.Header.Set("User-Agent", c.userAgent)
	resp, err := c.client.Do(req)
	switch {
	case err == nil:
		return resp, nil
	case errors.Is(err, context.DeadlineExceeded):
		return nil, context.DeadlineExceeded
	default:
		return nil, runner.Fail(apiUnreachable)
	}
}

func decodeResponse(r io.Reader, value any) error {
	body, err := io.ReadAll(io.LimitReader(r, maxResponse+1))
	if errors.Is(err, context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	if err != nil || len(body) > maxResponse || json.Unmarshal(body, value) != nil {
		return runner.Fail(invalidResponse)
	}
	return nil
}
