package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"html"
	"io"
	"math"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Code describes an operation without exposing request or response data.
type Code string

const (
	OK                    Code = "ok"
	InvalidFiles          Code = "invalid_credentials"
	InvalidFingerprintKey Code = "invalid_fingerprint_key"
	RateLimited           Code = "rate_limited"
	Timeout               Code = "timeout"
	Unavailable           Code = "unavailable"
	HTTP401               Code = "http_401"
	ChatRejected          Code = "chat_rejected"
	Rejected              Code = "rejected"
	NotMember             Code = "not_member"
	Restricted            Code = "restricted"
)

// Outcome describes delivery or chat access. RetryAfter is populated for rate limits
// that supply a delay.
type Outcome struct {
	Code       Code
	RetryAfter time.Duration
}

// RetryDelay reports when to retry a send. The first failure has attempt zero.
// A dropped part or successful send has no retry.
func (o Outcome) RetryDelay(attempt int) (time.Duration, bool) {
	if o.Code == RateLimited && o.RetryAfter > 0 {
		return o.RetryAfter, true
	}
	switch o.Code {
	case RateLimited, Timeout, Unavailable, InvalidFiles, ChatRejected, HTTP401:
		return min(time.Second<<min(max(attempt, 0), 9), 5*time.Minute), true
	case OK, InvalidFingerprintKey, Rejected, NotMember, Restricted:
	default:
	}
	return 0, false
}

const sendMessage = "sendMessage"

// Client sends Telegram notifications and observes access to the configured chat.
// A Client can be shared by the delivery loop and chat checker.
type Client struct {
	baseURL string
	http    *http.Client

	mu     sync.Mutex
	files  credentialFiles
	botID  int64
	health Health

	chatMu sync.Mutex
}

// New uses the Telegram Bot API and reads the credential files on first use.
// Subsequent operations poll both files at most once a second.
func New(botTokenFile, chatIDFile string) *Client {
	return NewWithTransport(botTokenFile, chatIDFile, nil)
}

// NewWithTransport uses a supplied HTTP transport, keeping the Bot API origin,
// timeout and redirect policy.
func NewWithTransport(botTokenFile, chatIDFile string, transport http.RoundTripper) *Client {
	return &Client{
		baseURL: "https://api.telegram.org",
		http: &http.Client{
			Timeout: 10 * time.Second, Transport: transport,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		files: credentialFiles{tokenFile: botTokenFile, chatIDFile: chatIDFile},
	}
}

type messageRequest struct {
	ChatID      string             `json:"chat_id"`
	Text        string             `json:"text"`
	ParseMode   string             `json:"parse_mode,omitempty"`
	Quiet       bool               `json:"disable_notification,omitempty"`
	LinkPreview linkPreviewOptions `json:"link_preview_options"`
}

type linkPreviewOptions struct {
	Disabled bool `json:"is_disabled"`
}

// Send attempts one real delivery of a rendered outbox part.
func (c *Client) Send(ctx context.Context, part Part, quiet bool) Outcome {
	outcome := c.send(ctx, part, quiet)
	c.mu.Lock()
	defer c.mu.Unlock()

	now := time.Now().UTC()
	c.health.LastSend = Observation{Outcome: outcome, At: now}
	if outcome.Code == OK {
		c.health.LastSuccessfulSend = now
	}
	return outcome
}

func (c *Client) send(ctx context.Context, part Part, quiet bool) Outcome {
	creds, code := c.loadCredentials()
	if code != OK {
		return Outcome{Code: code}
	}

	params := messageRequest{
		ChatID: creds.chatID, Text: part.Text, ParseMode: "HTML", Quiet: quiet,
		LinkPreview: linkPreviewOptions{Disabled: true},
	}
	outcome := c.sendOnce(ctx, creds.token, params)
	if outcome.Code == Rejected {
		params.ParseMode = ""
		params.Text = html.UnescapeString(part.Text)
		return c.sendOnce(ctx, creds.token, params)
	}
	return outcome
}

func (c *Client) sendOnce(ctx context.Context, token string, params messageRequest) Outcome {
	var message struct {
		ID *int64 `json:"message_id"`
	}
	outcome := c.call(ctx, token, sendMessage, params, &message)
	if outcome.Code == OK && message.ID == nil {
		return Outcome{Code: Unavailable}
	}
	return outcome
}

type apiResponse struct {
	OK          bool            `json:"ok"`
	ErrorCode   int             `json:"error_code"`
	Description string          `json:"description"`
	Result      json.RawMessage `json:"result"`
	Parameters  struct {
		RetryAfter int64 `json:"retry_after"`
	} `json:"parameters"`
}

func (c *Client) call(ctx context.Context, token, method string, params, result any) Outcome {
	outcome := c.request(ctx, token, method, params, result)
	c.mu.Lock()
	defer c.mu.Unlock()

	if token == c.files.current.token && (outcome.Code == HTTP401 || outcome.Code == OK) {
		c.health.TokenRejected = outcome.Code == HTTP401
	}
	return outcome
}

func (c *Client) request(ctx context.Context, token, method string, params, result any) Outcome {
	body, err := json.Marshal(params)
	if err != nil {
		return Outcome{Code: Unavailable}
	}
	u := c.baseURL + "/bot" + token + "/" + method
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return Outcome{Code: Unavailable}
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return requestFailure(err)
	}
	defer func() { _ = resp.Body.Close() }()

	return decodeResponse(resp, method, result)
}

func decodeResponse(resp *http.Response, method string, result any) Outcome {
	status := resp.StatusCode
	switch status {
	case http.StatusOK, http.StatusBadRequest, http.StatusTooManyRequests:
	default:
		return apiFailure(status, method, apiResponse{})
	}

	const maxResponseBytes = 1024 * 1024
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	var response apiResponse
	if err != nil || len(data) > maxResponseBytes || json.Unmarshal(data, &response) != nil {
		if status == http.StatusTooManyRequests || (err == nil && status == http.StatusBadRequest) {
			return apiFailure(status, method, apiResponse{})
		}
		return requestFailure(err)
	}
	if status != http.StatusOK {
		return apiFailure(status, method, response)
	}
	if !response.OK {
		return apiFailure(response.ErrorCode, method, response)
	}
	if bytes.Equal(response.Result, []byte("null")) ||
		json.Unmarshal(response.Result, result) != nil {
		return Outcome{Code: Unavailable}
	}
	return Outcome{Code: OK}
}

func requestFailure(err error) Outcome {
	if netErr, ok := errors.AsType[net.Error](err); ok && netErr.Timeout() {
		return Outcome{Code: Timeout}
	}
	return Outcome{Code: Unavailable}
}

func apiFailure(status int, method string, response apiResponse) Outcome {
	switch status {
	case http.StatusUnauthorized:
		return Outcome{Code: HTTP401}
	case http.StatusForbidden:
		return Outcome{Code: ChatRejected}
	case http.StatusTooManyRequests:
		seconds := min(max(response.Parameters.RetryAfter, 0), math.MaxInt64/int64(time.Second))
		return Outcome{Code: RateLimited, RetryAfter: time.Duration(seconds) * time.Second}
	case http.StatusBadRequest:
		if strings.Contains(strings.ToLower(response.Description), "chat not found") {
			return Outcome{Code: ChatRejected}
		}
		if method == sendMessage {
			return Outcome{Code: Rejected}
		}
	}
	return Outcome{Code: Unavailable}
}
