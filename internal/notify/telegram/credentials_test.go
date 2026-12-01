package telegram

import (
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func pollAgain(client *Client) {
	client.files.nextPoll = time.Time{}
}

func TestCredentialReload(t *testing.T) {
	t.Parallel()
	const nextChat = "@newchat"
	newBot := success(getMe, botResult)
	newBot.token = rotatedToken
	newChat := success(getChat, privateResult)
	newChat.token = rotatedToken
	newChat.check = checkChatParams(t, nextChat, 0)
	changedChat := success(getChat, privateResult)
	changedChat.check = newChat.check

	client := scriptedClient(t,
		success(getMe, botResult), success(getChat, privateResult),
		success(getChat, privateResult), changedChat, newBot, newChat,
	)
	key := []byte("test-store-key")
	fingerprint, code := client.Fingerprint(key)
	if code != OK || !validFingerprint(fingerprint) {
		t.Fatalf("unexpected initial fingerprint, code %q", code)
	}
	const wantFingerprint = "15a812a923c1f9960ccbc50824fb25467af5449c9e34c001e1538c12f360ea9b"
	if fingerprint != wantFingerprint {
		t.Errorf("fingerprint does not match the HMAC of both exact file contents")
	}
	otherKey, code := client.Fingerprint([]byte("other-store-key"))
	if code != OK || otherKey == fingerprint {
		t.Error("changing the HMAC key must change the fingerprint")
	}
	assertOutcome(t, client.CheckChat(t.Context()), Outcome{Code: OK})
	assertOutcome(t, client.CheckChat(t.Context()), Outcome{Code: OK})

	update := client.files.chatIDFile + ".new"
	writeFile(t, update, nextChat+"\n")
	if err := os.Rename(update, client.files.chatIDFile); err != nil {
		t.Fatal(err)
	}
	<-time.After(time.Until(client.files.nextPoll))
	chatFingerprint, code := client.Fingerprint(key)
	if code != OK || !validFingerprint(chatFingerprint) || chatFingerprint == fingerprint {
		t.Fatalf("chat rotation did not change the fingerprint, code %q", code)
	}
	assertOutcome(t, client.CheckChat(t.Context()), Outcome{Code: OK})

	rewriteWithOriginalMtime(t, client.files.tokenFile, rotatedToken+"\n")
	pollAgain(client)
	tokenFingerprint, code := client.Fingerprint(key)
	if code != OK || !validFingerprint(tokenFingerprint) || tokenFingerprint == chatFingerprint {
		t.Fatalf(
			"token rotation for the same bot and chat did not change the fingerprint, code %q",
			code,
		)
	}
	assertOutcome(t, client.CheckChat(t.Context()), Outcome{Code: OK})
	assertHygiene(t, fingerprint, otherKey, chatFingerprint, tokenFingerprint, client.Health())
}

func rewriteWithOriginalMtime(t *testing.T, path, contents string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, path, contents)
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
}

func validFingerprint(digest string) bool {
	raw, err := hex.DecodeString(digest)
	return err == nil && len(raw) == 32
}

func TestInvalidCredentials(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		token  string
		chatID string
	}{
		{"empty token", "", testChatID},
		{"empty chat", testToken, " \n"},
		{"malformed token", failureText, testChatID},
		{"embedded path", testToken + "/getMe", testChatID},
		{"malformed chat", testToken, failureText},
		{"malformed channel username", testToken, "@dash-not-allowed"},
		{"zero chat", testToken, "0"},
		{"large token file", testToken + strings.Repeat("A", 4096), testChatID},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := scriptedClient(t)
			writeFile(t, client.files.tokenFile, tc.token)
			writeFile(t, client.files.chatIDFile, tc.chatID)
			assertInvalidFiles(t, client)
		})
	}
}

func assertInvalidFiles(t *testing.T, client *Client) {
	t.Helper()
	fingerprint, code := client.Fingerprint([]byte("test-store-key"))
	if code != InvalidFiles || fingerprint != "" {
		t.Errorf("unexpected invalid credential code %q", code)
	}
	assertOutcome(t, client.Send(t.Context(), Part{Text: testMessage}, false),
		Outcome{Code: InvalidFiles})
	assertOutcome(t, client.CheckChat(t.Context()), Outcome{Code: InvalidFiles})
	assertHygiene(t, fingerprint, code, client.Health())
}

func TestInvalidCredentialReloadRecovers(t *testing.T) {
	t.Parallel()
	client := scriptedClient(t, success(sendMessage, testSendResult),
		success(sendMessage, testSendResult))
	if digest, code := client.Fingerprint(nil); digest != "" || code != InvalidFingerprintKey {
		t.Fatalf("unexpected empty key code %q", code)
	}
	part := Part{Text: testMessage}
	assertOutcome(t, client.Send(t.Context(), part, false), Outcome{Code: OK})
	tokenFile := client.files.tokenFile
	client.files.tokenFile = filepath.Join(filepath.Dir(tokenFile), failureText)
	pollAgain(client)
	assertInvalidFiles(t, client)

	client.files.tokenFile = tokenFile
	pollAgain(client)
	assertOutcome(t, client.Send(t.Context(), part, false), Outcome{Code: OK})
}
