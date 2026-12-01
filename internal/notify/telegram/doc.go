// Package telegram renders Argus notifications and sends individual outbox parts
// to the Telegram Bot API. The caller owns batching, scheduling and acknowledgements.
//
// Outcomes use a fixed vocabulary:
//
//   - ok: Telegram accepted the send, or the chat check passed.
//   - invalid_credentials: a credential file is unreadable, empty or invalid.
//   - invalid_fingerprint_key: the fingerprint caller supplied an empty key.
//   - rate_limited: Telegram returned 429. RetryAfter is its delay, if supplied.
//   - timeout: the HTTP request or response timed out.
//   - unavailable: a connection failure, unexpected response or other HTTP failure.
//   - http_401: Telegram rejected the token.
//   - chat_rejected: Telegram returned 403 or 400 for a missing chat.
//   - rejected: Telegram rejected the HTML message with another 400 and the
//     single plain-text attempt also failed. The caller can drop this part.
//   - not_member: the bot left or was removed from the chat.
//   - restricted: the bot's membership does not permit it to send messages.
package telegram
