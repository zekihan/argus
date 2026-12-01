package telegram

import (
	"context"
	"time"
)

// Observation records a completed operation. At is zero before the first attempt.
type Observation struct {
	At      time.Time
	Outcome Outcome
}

// Health is a snapshot of the notifier's process-local signals.
type Health struct {
	LastSend           Observation
	LastChatCheck      Observation
	LastSuccessfulSend time.Time
	TokenRejected      bool
}

// Freshness describes the age of the last successful real send.
type Freshness string

const (
	Pending Freshness = "pending"
	Fresh   Freshness = "ok"
	Stale   Freshness = "stale"
)

// RealSend reports whether a real send has succeeded within eight days.
func (h Health) RealSend(now time.Time) Freshness {
	switch {
	case h.LastSuccessfulSend.IsZero():
		return Pending
	case now.Sub(h.LastSuccessfulSend) > 8*24*time.Hour:
		return Stale
	default:
		return Fresh
	}
}

// Health returns a snapshot without making any requests.
func (c *Client) Health() Health {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.health
}

// CheckChat checks the configured chat and the bot's membership, if applicable.
// The caller schedules it every five minutes.
func (c *Client) CheckChat(ctx context.Context) Outcome {
	c.chatMu.Lock()
	defer c.chatMu.Unlock()

	outcome := c.checkChat(ctx)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.health.LastChatCheck = Observation{Outcome: outcome, At: time.Now().UTC()}
	return outcome
}

type chatRequest struct {
	ChatID string `json:"chat_id"`
	UserID int64  `json:"user_id,omitempty"`
}

func (c *Client) checkChat(ctx context.Context) Outcome {
	creds, code := c.loadCredentials()
	if code != OK {
		return Outcome{Code: code}
	}
	id, outcome := c.botUserID(ctx, creds.token)
	if outcome.Code != OK {
		return outcome
	}

	params := chatRequest{ChatID: creds.chatID}
	var chat struct {
		Type string `json:"type"`
	}
	outcome = c.call(ctx, creds.token, "getChat", params, &chat)
	if outcome.Code != OK {
		return outcome
	}
	switch chat.Type {
	case "private":
		return outcome
	case "group", "supergroup", "channel":
		params.UserID = id
		return c.checkMembership(ctx, creds.token, params)
	default:
		return Outcome{Code: Unavailable}
	}
}

func (c *Client) botUserID(ctx context.Context, token string) (int64, Outcome) {
	c.mu.Lock()
	id := c.botID
	if token != c.files.current.token {
		id = 0
	}
	c.mu.Unlock()
	if id != 0 {
		return id, Outcome{Code: OK}
	}
	var bot struct {
		ID int64 `json:"id"`
	}
	outcome := c.call(ctx, token, "getMe", struct{}{}, &bot)
	if outcome.Code != OK {
		return 0, outcome
	}
	if bot.ID <= 0 {
		return 0, Outcome{Code: Unavailable}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if token == c.files.current.token {
		c.botID = bot.ID
	}
	return bot.ID, outcome
}

func (c *Client) checkMembership(ctx context.Context, token string, params chatRequest) Outcome {
	var member struct {
		Status          string `json:"status"`
		IsMember        bool   `json:"is_member"`
		CanSendMessages bool   `json:"can_send_messages"`
	}
	outcome := c.call(ctx, token, "getChatMember", params, &member)
	if outcome.Code != OK {
		return outcome
	}
	switch member.Status {
	case "member", "administrator", "creator":
		return outcome
	case "restricted":
		if member.IsMember && member.CanSendMessages {
			return outcome
		}
		return Outcome{Code: Restricted}
	case "left", "kicked":
		return Outcome{Code: NotMember}
	default:
		return Outcome{Code: Unavailable}
	}
}
