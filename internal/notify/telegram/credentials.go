package telegram

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const credentialPollInterval = time.Second

var (
	tokenPattern    = regexp.MustCompile(`^[1-9][0-9]*:[A-Za-z0-9_-]+$`)
	usernamePattern = regexp.MustCompile(`^@[A-Za-z0-9_]+$`)
)

type credentials struct {
	token, chatID      string
	tokenFileContents  string
	chatIDFileContents string
}

type credentialFiles struct {
	tokenFile, chatIDFile string
	nextPoll              time.Time
	current               credentials
	code                  Code
}

// Fingerprint returns a hex-encoded HMAC-SHA256 for the caller's private store metadata.
func (c *Client) Fingerprint(key []byte) (string, Code) {
	if len(key) == 0 {
		return "", InvalidFingerprintKey
	}
	creds, code := c.loadCredentials()
	if code != OK {
		return "", code
	}

	mac := hmac.New(sha256.New, key)
	// Validated files contain no NUL, so the boundary between them is unambiguous.
	contents := []byte(creds.tokenFileContents + "\x00" + creds.chatIDFileContents)
	_, _ = mac.Write(contents)
	return hex.EncodeToString(mac.Sum(nil)), OK
}

func (c *Client) loadCredentials() (credentials, Code) {
	c.mu.Lock()
	defer c.mu.Unlock()

	files := &c.files
	if now := time.Now(); !now.Before(files.nextPoll) {
		files.nextPoll = now.Add(credentialPollInterval)
		files.code = InvalidFiles
		if creds, valid := files.read(); valid {
			if creds.token != files.current.token {
				c.botID = 0
				c.health.TokenRejected = false
			}
			files.current, files.code = creds, OK
		}
	}
	if files.code != OK {
		return credentials{}, files.code
	}
	return files.current, OK
}

func (f *credentialFiles) read() (credentials, bool) {
	tokenFile, chatIDFile := readCredential(f.tokenFile), readCredential(f.chatIDFile)
	token, chatID := strings.TrimSpace(tokenFile), strings.TrimSpace(chatIDFile)
	if !tokenPattern.MatchString(token) || !validChatID(chatID) {
		return credentials{}, false
	}
	return credentials{
		token: token, chatID: chatID,
		tokenFileContents: tokenFile, chatIDFileContents: chatIDFile,
	}, true
}

func readCredential(path string) string {
	const maxCredentialBytes = 4096
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return ""
	}
	file, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, maxCredentialBytes+1))
	if err != nil || len(data) > maxCredentialBytes {
		return ""
	}
	return string(data)
}

func validChatID(chatID string) bool {
	if strings.HasPrefix(chatID, "@") {
		return usernamePattern.MatchString(chatID)
	}
	id, err := strconv.ParseInt(chatID, 10, 64)
	return err == nil && id != 0
}
