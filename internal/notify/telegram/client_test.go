package telegram

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	testToken        = "123:motley_Token-secret"
	rotatedToken     = "123:rotate_Token-secret"
	testChatID       = "-100123"
	testMessage      = "ready &amp; &lt;set&gt; &amp;lt;"
	testPlainMessage = "ready & <set> &lt;"
	testSendResult   = `{"message_id":42}`
	failureText      = "do not disclose raw error text: " + testToken
)

type apiReply struct {
	method string
	token  string
	status int
	body   string
	check  func(*http.Request)
}

func success(method, result string) apiReply {
	return apiReply{
		method: method, status: http.StatusOK,
		body: `{"ok":true,"result":` + result + `}`,
	}
}

func failure(method string, status int, description string) apiReply {
	return apiReply{
		method: method, status: status,
		body: fmt.Sprintf(`{"ok":false,"error_code":%d,"description":%q}`,
			status, description+" "+failureText),
	}
}

func newTestClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	dir := t.TempDir()
	tokenFile, chatFile := filepath.Join(dir, "token"), filepath.Join(dir, "chat_id")
	writeFile(t, tokenFile, testToken+"\n")
	writeFile(t, chatFile, testChatID+"\n")
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client := New(tokenFile, chatFile)
	client.baseURL = server.URL
	return client
}

func scriptedClient(t *testing.T, replies ...apiReply) *Client {
	t.Helper()
	var calls atomic.Int64
	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		index := calls.Add(1) - 1
		if index >= int64(len(replies)) {
			t.Errorf("unexpected request after %d replies", len(replies))
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		reply := replies[index]
		token := reply.token
		if token == "" {
			token = testToken
		}
		if r.Method != http.MethodPost || r.URL.Path != "/bot"+token+"/"+reply.method ||
			r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("request %d does not match POST %s", index+1, reply.method)
		}
		if reply.check != nil {
			reply.check(r)
		}
		w.WriteHeader(reply.status)
		_, _ = io.WriteString(w, reply.body)
	})
	t.Cleanup(func() {
		if got := calls.Load(); got != int64(len(replies)) {
			t.Errorf("got %d requests, want %d", got, len(replies))
		}
	})
	return client
}

func writeFile(t *testing.T, path, value string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(value), 0o600); err != nil {
		t.Fatal(err)
	}
}

func assertHygiene(t *testing.T, values ...any) {
	t.Helper()
	for _, value := range values {
		display := fmt.Sprintf("%+v", value)
		for _, secret := range []string{testToken, rotatedToken, testChatID, "raw error text"} {
			if strings.Contains(display, secret) {
				t.Errorf("returned %T contains confidential data", value)
			}
		}
	}
}

func assertOutcome(t *testing.T, got, want Outcome) {
	t.Helper()
	assertHygiene(t, got)
	if got != want {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func checkSend(t *testing.T, text, mode string, quiet bool) func(*http.Request) {
	t.Helper()
	return func(r *http.Request) {
		var params map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&params); err != nil {
			t.Error("invalid sendMessage JSON")
			return
		}
		want := map[string]string{
			"chat_id":              fmt.Sprintf("%q", testChatID),
			"text":                 fmt.Sprintf("%q", text),
			"link_preview_options": `{"is_disabled":true}`,
			"parse_mode":           "",
			"disable_notification": "",
		}
		if mode != "" {
			want["parse_mode"] = fmt.Sprintf("%q", mode)
		}
		if quiet {
			want["disable_notification"] = "true"
		}
		for key, expected := range want {
			// JSON may encode '<', '>' and '&' as Unicode escapes.
			field := string(params[key])
			if key == "text" {
				var contents string
				if err := json.Unmarshal(params[key], &contents); err != nil || contents != text {
					t.Errorf("text = %q, want %q", contents, text)
				}
			} else if field != expected {
				t.Errorf("%s = %q, want %q", key, field, expected)
			}
		}
	}
}

func TestSendOutcomes(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		reply apiReply
		want  Outcome
	}{
		{"ok", success(sendMessage, testSendResult), Outcome{Code: OK}},
		{
			"chat not found",
			failure(sendMessage, http.StatusBadRequest, "Bad Request: chat not found"),
			Outcome{Code: ChatRejected},
		},
		{"403", failure(sendMessage, http.StatusForbidden, "blocked"), Outcome{Code: ChatRejected}},
		{
			"401",
			failure(sendMessage, http.StatusUnauthorized, "unauthorized"),
			Outcome{Code: HTTP401},
		},
		{
			"500",
			failure(sendMessage, http.StatusInternalServerError, "backend"),
			Outcome{Code: Unavailable},
		},
		{
			"429",
			apiReply{
				method: sendMessage,
				status: http.StatusTooManyRequests,
				body: fmt.Sprintf(
					`{"ok":false,"description":%q,"parameters":{"retry_after":17}}`,
					failureText,
				),
			},
			Outcome{Code: RateLimited, RetryAfter: 17 * time.Second},
		},
		{
			"429 no delay",
			failure(sendMessage, http.StatusTooManyRequests, "busy"),
			Outcome{Code: RateLimited},
		},
		{
			"429 oversized delay",
			apiReply{
				method: sendMessage,
				status: http.StatusTooManyRequests,
				body: fmt.Sprintf(
					`{"ok":false,"description":%q,"parameters":{"retry_after":%d}}`,
					failureText,
					int64(math.MaxInt64),
				),
			},
			Outcome{Code: RateLimited, RetryAfter: math.MaxInt64 - math.MaxInt64%time.Second},
		},
		{
			"invalid response",
			apiReply{method: sendMessage, status: http.StatusOK, body: failureText},
			Outcome{Code: Unavailable},
		},
		{"API error in 200", apiReply{
			method: sendMessage, status: http.StatusOK,
			body: failure(sendMessage, http.StatusUnauthorized, "").body,
		}, Outcome{Code: HTTP401}},
		{"missing result", apiReply{
			method: sendMessage, status: http.StatusOK,
			body: fmt.Sprintf(`{"ok":true,"description":%q}`, failureText),
		}, Outcome{Code: Unavailable}},
		{
			"missing message id", success(sendMessage, fmt.Sprintf(`{"text":%q}`, failureText)),
			Outcome{Code: Unavailable},
		},
		{"oversized response", apiReply{
			method: sendMessage, status: http.StatusOK,
			body: strings.Repeat("x", 1024*1024) + failureText,
		}, Outcome{Code: Unavailable}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tc.reply.check = checkSend(t, testMessage, "HTML", false)
			client := scriptedClient(t, tc.reply)
			outcome := client.Send(t.Context(), Part{Text: testMessage}, false)
			assertOutcome(t, outcome, tc.want)
			health := client.Health()
			assertHygiene(t, health)
			if health.LastSend.At.IsZero() || health.LastSend.Outcome != outcome ||
				health.TokenRejected != (outcome.Code == HTTP401) {
				t.Errorf("unexpected send health %+v", health)
			}
		})
	}
}

func TestSendFallback(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		fallback apiReply
		want     Code
		tokenBad bool
	}{
		{"accepted", success(sendMessage, testSendResult), OK, false},
		{
			"parse error",
			failure(sendMessage, http.StatusBadRequest, "parse error"),
			Rejected,
			false,
		},
		{
			"server error",
			failure(sendMessage, http.StatusBadGateway, "backend"),
			Unavailable,
			false,
		},
		{
			"token rejected",
			failure(sendMessage, http.StatusUnauthorized, "unauthorized"),
			HTTP401,
			true,
		},
		{
			"chat missing",
			failure(sendMessage, http.StatusBadRequest, "chat not found"),
			ChatRejected,
			false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			first := failure(sendMessage, http.StatusBadRequest, "parse error")
			first.check = checkSend(t, testMessage, "HTML", true)
			tc.fallback.check = checkSend(t, testPlainMessage, "", true)
			client := scriptedClient(t, first, tc.fallback)
			assertOutcome(t, client.Send(t.Context(), Part{Text: testMessage}, true),
				Outcome{Code: tc.want})
			health := client.Health()
			assertHygiene(t, health)
			if health.TokenRejected != tc.tokenBad ||
				health.LastSuccessfulSend.IsZero() != (tc.want != OK) {
				t.Errorf("unexpected fallback health %+v", health)
			}
		})
	}
}

func TestSendTimeout(t *testing.T) {
	t.Parallel()
	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/bot"+testToken+"/"+sendMessage {
			t.Error("unexpected Telegram endpoint")
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, failureText)
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Error("failed to flush fake Telegram response")
		}
		<-r.Context().Done()
	})
	client.http.Timeout = 250 * time.Millisecond
	assertOutcome(
		t,
		client.Send(t.Context(), Part{Text: testMessage}, false),
		Outcome{Code: Timeout},
	)
	assertHygiene(t, client.Health())
}

type failingTransport struct{}

func (failingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New(failureText)
}

func TestSendTransportFailure(t *testing.T) {
	t.Parallel()
	client := scriptedClient(t)
	client.http.Transport = failingTransport{}
	assertOutcome(
		t,
		client.Send(t.Context(), Part{Text: testMessage}, false),
		Outcome{Code: Unavailable},
	)
	assertHygiene(t, client.Health())
}

func TestSendRedirect(t *testing.T) {
	t.Parallel()
	destination := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("redirect forwarded the request")
	}))
	t.Cleanup(destination.Close)
	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, destination.URL+"/"+testToken, http.StatusTemporaryRedirect)
	})
	assertOutcome(
		t,
		client.Send(t.Context(), Part{Text: testMessage}, false),
		Outcome{Code: Unavailable},
	)
	assertHygiene(t, client.Health())
}

func TestRetryDelay(t *testing.T) {
	t.Parallel()
	tests := []struct {
		outcome Outcome
		attempt int
		delay   time.Duration
		retry   bool
	}{
		{Outcome{Code: RateLimited, RetryAfter: 7 * time.Minute}, 3, 7 * time.Minute, true},
		{Outcome{Code: RateLimited}, 0, time.Second, true},
		{Outcome{Code: Timeout}, 1, 2 * time.Second, true},
		{Outcome{Code: Unavailable}, 2, 4 * time.Second, true},
		{Outcome{Code: InvalidFiles}, 3, 8 * time.Second, true},
		{Outcome{Code: HTTP401}, -1, time.Second, true},
		{Outcome{Code: ChatRejected}, math.MaxInt, 5 * time.Minute, true},
		{Outcome{Code: Rejected}, 0, 0, false},
		{Outcome{Code: OK}, 0, 0, false},
	}
	for _, tc := range tests {
		got, retry := tc.outcome.RetryDelay(tc.attempt)
		if got != tc.delay || retry != tc.retry {
			t.Errorf("retry %v (attempt %d) = (%v, %t), want (%v, %t)",
				tc.outcome, tc.attempt, got, retry, tc.delay, tc.retry)
		}
	}
}
