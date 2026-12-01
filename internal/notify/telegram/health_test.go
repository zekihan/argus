package telegram

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"
)

const (
	getMe         = "getMe"
	getChat       = "getChat"
	getChatMember = "getChatMember"
	botResult     = `{"id":123,"is_bot":true}`
	groupResult   = `{"type":"group"}`
	privateResult = `{"type":"private"}`
)

func checkChatParams(t *testing.T, chatID string, userID int64) func(*http.Request) {
	t.Helper()
	return func(r *http.Request) {
		var params chatRequest
		if err := json.NewDecoder(r.Body).Decode(&params); err != nil {
			t.Error("invalid chat request JSON")
		}
		if params != (chatRequest{ChatID: chatID, UserID: userID}) {
			t.Error("unexpected chat request parameters")
		}
	}
}

func TestCheckChat(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		chatType   string
		membership string
		want       Code
	}{
		{"private", "private", "", OK},
		{"group member", "group", `{"status":"member"}`, OK},
		{"group creator", "group", `{"status":"creator"}`, OK},
		{"channel admin", "channel", `{"status":"administrator"}`, OK},
		{"left", "group", `{"status":"left"}`, NotMember},
		{"kicked", "channel", `{"status":"kicked"}`, NotMember},
		{
			"restricted allowed", "supergroup",
			`{"status":"restricted","is_member":true,"can_send_messages":true}`, OK,
		},
		{
			"restricted cannot send", "supergroup",
			`{"status":"restricted","is_member":true,"can_send_messages":false}`, Restricted,
		},
		{
			"restricted nonmember", "supergroup",
			`{"status":"restricted","is_member":false,"can_send_messages":true}`, Restricted,
		},
		{"unknown membership", "group", fmt.Sprintf(`{"status":%q}`, failureText), Unavailable},
		{"unknown chat type", failureText, "", Unavailable},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			chat := success(getChat, fmt.Sprintf(`{"type":%q}`, tc.chatType))
			chat.check = checkChatParams(t, testChatID, 0)
			replies := []apiReply{success(getMe, botResult), chat}
			if tc.membership != "" {
				member := success(getChatMember, tc.membership)
				member.check = checkChatParams(t, testChatID, 123)
				replies = append(replies, member)
			}
			client := scriptedClient(t, replies...)
			outcome := client.CheckChat(t.Context())
			assertOutcome(t, outcome, Outcome{Code: tc.want})
			health := client.Health()
			assertHygiene(t, health)
			if health.LastChatCheck.At.IsZero() || health.LastChatCheck.Outcome != outcome ||
				!health.LastSend.At.IsZero() || health.TokenRejected {
				t.Errorf("unexpected chat health %+v", health)
			}
		})
	}
}

func TestCheckChatFailures(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		replies []apiReply
		want    Code
	}{
		{"authentication in getMe", []apiReply{
			failure(getMe, http.StatusUnauthorized, "unauthorized"),
		}, HTTP401},
		{"authentication in getChat", []apiReply{
			success(getMe, botResult), failure(getChat, http.StatusUnauthorized, "unauthorized"),
		}, HTTP401},
		{"authentication in getChatMember", []apiReply{
			success(getMe, botResult), success(getChat, groupResult),
			failure(getChatMember, http.StatusUnauthorized, "unauthorized"),
		}, HTTP401},
		{"forbidden", []apiReply{
			success(getMe, botResult), success(getChat, groupResult),
			failure(getChatMember, http.StatusForbidden, "blocked"),
		}, ChatRejected},
		{"chat not found", []apiReply{
			success(getMe, botResult), failure(getChat, http.StatusBadRequest, "chat not found"),
		}, ChatRejected},
		{"other 400", []apiReply{
			success(getMe, botResult), failure(getChat, http.StatusBadRequest, "bad request"),
		}, Unavailable},
		{"bad bot id", []apiReply{
			success(getMe, fmt.Sprintf(`{"description":%q}`, failureText)),
		}, Unavailable},
		{"rate limited", []apiReply{
			failure(getMe, http.StatusTooManyRequests, "busy"),
		}, RateLimited},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := scriptedClient(t, tc.replies...)
			assertOutcome(t, client.CheckChat(t.Context()), Outcome{Code: tc.want})
			health := client.Health()
			assertHygiene(t, health)
			if health.TokenRejected != (tc.want == HTTP401) {
				t.Errorf("unexpected token health %+v", health)
			}
		})
	}
}

func TestHealth(t *testing.T) {
	t.Parallel()
	client := scriptedClient(t,
		failure(sendMessage, http.StatusUnauthorized, "unauthorized"),
		failure(sendMessage, http.StatusBadGateway, "backend"),
		success(getMe, botResult), success(getChat, privateResult),
		success(sendMessage, testSendResult),
		failure(sendMessage, http.StatusForbidden, "blocked"),
	)
	if start := client.Health(); start != (Health{}) || start.RealSend(time.Now()) != Pending {
		t.Fatalf("unexpected initial health %+v", start)
	}

	part := Part{Text: testMessage}
	assertOutcome(t, client.Send(t.Context(), part, false), Outcome{Code: HTTP401})
	assertOutcome(t, client.Send(t.Context(), part, false), Outcome{Code: Unavailable})
	if afterFailures := client.Health(); !afterFailures.TokenRejected ||
		afterFailures.RealSend(time.Now()) != Pending {
		t.Fatalf("unexpected health after failures %+v", afterFailures)
	}

	assertOutcome(t, client.CheckChat(t.Context()), Outcome{Code: OK})
	if afterCheck := client.Health(); afterCheck.TokenRejected ||
		afterCheck.RealSend(time.Now()) != Pending {
		t.Fatalf("unexpected health after chat check %+v", afterCheck)
	}

	start := time.Now()
	assertOutcome(t, client.Send(t.Context(), part, false), Outcome{Code: OK})
	sent := client.Health()
	if sent.LastSuccessfulSend.Before(start) || sent.LastSuccessfulSend.After(time.Now()) ||
		sent.LastSuccessfulSend != sent.LastSend.At {
		t.Fatalf("unexpected successful send timestamp %+v", sent)
	}
	assertOutcome(t, client.Send(t.Context(), part, false), Outcome{Code: ChatRejected})
	failed := client.Health()
	assertHygiene(t, failed)
	if failed.LastSuccessfulSend != sent.LastSuccessfulSend ||
		failed.LastChatCheck != sent.LastChatCheck {
		t.Fatalf("failed send changed unrelated health %+v", failed)
	}
	limit := sent.LastSuccessfulSend.Add(8 * 24 * time.Hour)
	if failed.RealSend(limit) != Fresh || failed.RealSend(limit.Add(time.Nanosecond)) != Stale {
		t.Error("incorrect real send freshness at the eight-day boundary")
	}
}
