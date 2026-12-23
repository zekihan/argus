package journey

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
)

const vaultOrigin = "https://passwordmanager.noqer.com"

type login struct {
	Token         string `json:"access_token"`
	Key           string `json:"Key"`
	Kdf           *int   `json:"Kdf"`
	KdfIterations int    `json:"KdfIterations"`
}

// API login fetches the wrapped user key. The master password stays local.
func (r runner) vault(ctx context.Context) bool {
	itemID, email, password := r.secret("item"), r.secret("email"), r.secret("password")
	user, secret := r.secret("client-id"), r.secret("client-secret")
	if !id.MatchString(itemID) || !strings.HasPrefix(user, "user.") || secret == "" ||
		email == "" ||
		password == "" {
		return false
	}
	form := url.Values{
		"grant_type":       {"client_credentials"},
		"scope":            {"api"},
		"client_id":        {user},
		"client_secret":    {secret},
		"deviceType":       {"8"},
		"deviceName":       {"Argus"},
		"deviceIdentifier": {"e39c8972-51f8-45ca-bd8c-0e23288adf43"},
	}
	req, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		vaultOrigin+"/identity/connect/token",
		strings.NewReader(form.Encode()),
	)
	if err != nil {
		return false
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var auth login
	if json.Unmarshal(fetch(r.client, req), &auth) != nil || auth.Token == "" {
		return false
	}
	key := auth.unlock(email, password)
	if len(key) != 64 {
		return false
	}
	data := r.get(ctx, vaultOrigin+"/api/ciphers/"+itemID, "Authorization", "Bearer ", auth.Token)
	return openedNote(key, itemID, data)
}

func openedNote(key []byte, itemID string, data []byte) bool {
	var item struct {
		ID             string  `json:"id"`
		Key            string  `json:"key"`
		Name           string  `json:"name"`
		Notes          string  `json:"notes"`
		Type           int     `json:"type"`
		DeletedDate    *string `json:"deletedDate"`
		OrganizationID *string `json:"organizationId"`
	}
	if json.Unmarshal(data, &item) != nil || item.ID != itemID || item.Type != 2 ||
		item.DeletedDate != nil ||
		item.OrganizationID != nil {
		return false
	}
	if item.Key != "" {
		key = openField(key, item.Key)
	}
	return string(openField(key, item.Name)) == "Argus control" &&
		string(openField(key, item.Notes)) == "Argus vault control 0327"
}

func (a login) unlock(email, password string) []byte {
	// Only the synthetic account's PBKDF2 profile is supported. Bound work even
	// when the server sends unexpected parameters.
	if a.Kdf == nil || *a.Kdf != 0 || a.KdfIterations < 600000 || a.KdfIterations > 2000000 {
		return nil
	}
	master, err := pbkdf2.Key(
		sha256.New,
		password,
		[]byte(strings.ToLower(strings.TrimSpace(email))),
		a.KdfIterations,
		32,
	)
	if err != nil {
		return nil
	}
	enc, err := hkdf.Expand(sha256.New, master, "enc", 32)
	if err != nil {
		return nil
	}
	mac, err := hkdf.Expand(sha256.New, master, "mac", 32)
	if err != nil {
		return nil
	}
	return openField(append(enc, mac...), a.Key)
}

// Bitwarden EncString type 2 authenticates IV and ciphertext before CBC decryption.
func openField(key []byte, field string) []byte {
	body, ok := strings.CutPrefix(field, "2.")
	parts := strings.SplitN(body, "|", 3)
	if !ok || len(key) != 64 || len(parts) != 3 {
		return nil
	}
	iv, e1 := base64.StdEncoding.DecodeString(parts[0])
	encrypted, e2 := base64.StdEncoding.DecodeString(parts[1])
	tag, e3 := base64.StdEncoding.DecodeString(parts[2])
	if e1 != nil || e2 != nil || e3 != nil || len(iv) != aes.BlockSize || len(encrypted) == 0 ||
		len(encrypted)%aes.BlockSize != 0 {
		return nil
	}
	mac := hmac.New(sha256.New, key[32:])
	mac.Write(iv)
	mac.Write(encrypted)
	if !hmac.Equal(mac.Sum(nil), tag) {
		return nil
	}
	block, err := aes.NewCipher(key[:32])
	if err != nil {
		return nil
	}
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(encrypted, encrypted)
	return unpad(encrypted)
}

func unpad(encrypted []byte) []byte {
	pad := encrypted[len(encrypted)-1]
	if pad == 0 || pad > aes.BlockSize ||
		!bytes.HasSuffix(encrypted, bytes.Repeat([]byte{pad}, int(pad))) {
		return nil
	}
	return encrypted[:len(encrypted)-int(pad)]
}
