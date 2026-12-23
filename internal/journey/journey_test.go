package journey

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

type transport func(*http.Request) *http.Response

func (f transport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req), nil }
func answer(body string) *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}
}

func TestVault(t *testing.T) {
	t.Parallel()
	keys := map[string]string{
		"item":          "01234567-1234-1234-1234-012345678901",
		"email":         "test@example.invalid",
		"password":      "test-only",
		"client-id":     "user.dummy",
		"client-secret": "fake",
	}
	token, err := os.ReadFile("testdata/login.json")
	if err != nil {
		t.Fatal(err)
	}
	note, err := os.ReadFile("testdata/note.json")
	if err != nil {
		t.Fatal(err)
	}
	r := runner{
		secret: func(key string) string { return keys[key] },
		client: &http.Client{Transport: transport(func(req *http.Request) *http.Response {
			if req.Method == http.MethodPost && req.URL.Path == "/identity/connect/token" &&
				req.PostFormValue("client_secret") == "fake" &&
				req.PostFormValue("password") == "" {
				return answer(string(token))
			}
			if req.Method == http.MethodGet && req.URL.Path == "/api/ciphers/"+keys["item"] &&
				req.Header.Get("Authorization") == "Bearer synthetic" {
				return answer(string(note))
			}
			t.Fatal("unexpected vault request")
			return nil
		})},
	}
	if !r.vault(t.Context()) {
		t.Fatal("expected decrypted secure note")
	}
	keys["password"] = "wrong"
	if r.vault(t.Context()) {
		t.Fatal("wrong password accepted")
	}
	keys["password"] = "test-only"
	note = bytes.Replace(note, []byte(`"notes": "2.A`), []byte(`"notes": "2.B`), 1)
	if r.vault(t.Context()) {
		t.Fatal("invalid note accepted")
	}
}

func TestPhotoAndSearch(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 96, 64))); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(buf.Bytes())
	keys := map[string]string{
		"asset":     "01234567-1234-1234-1234-012345678901",
		"sha256":    hex.EncodeToString(digest[:]),
		"immich":    "photo",
		"paperless": "search",
	}
	result := `{"count":1,"results":[{"id":2,"title":"Argus search control","content":"Argus search control. Kingfisheramberquartz marks the sample page."}]}`
	r := runner{
		secret: func(key string) string { return keys[key] },
		client: &http.Client{Transport: transport(func(req *http.Request) *http.Response {
			if req.URL.Path == "/api/assets/"+keys["asset"]+"/original" &&
				req.Header.Get("x-api-key") == "photo" {
				return answer(buf.String())
			}
			if req.URL.Query().Get("query") == marker &&
				req.Header.Get("Authorization") == "Token search" {
				return answer(result)
			}
			t.Fatal("unexpected path or token")
			return nil
		})},
	}
	if !r.search(t.Context()) || !r.photo(t.Context()) {
		t.Fatal("fixtures rejected")
	}
	result = strings.Replace(result, marker, "changed", 1)
	buf.WriteString("changed")
	if r.search(t.Context()) || r.photo(t.Context()) {
		t.Fatal("incorrect content accepted")
	}
}

func TestSensor(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, time.December, 23, 12, 0, 0, 0, time.UTC)
	good := `{"entity_id":"sensor.ups_input_voltage","state":"210.5","last_reported":"2026-12-23T11:59:00Z","attributes":{"unit_of_measurement":"V","device_class":"voltage"}}`
	if !current([]byte(good), now) {
		t.Fatal("fresh voltage reading rejected")
	}
	for old, bad := range map[string]string{"210.5": "unavailable", "11:59": "11:32", "11:59:00": "12:01:00", "ups": "other", "V": "kWh"} {
		if current([]byte(strings.Replace(good, old, bad, 1)), now) {
			t.Fatal("invalid reading accepted")
		}
	}
}

func TestAttempt(t *testing.T) {
	t.Parallel()
	calls := 0
	fn := attempt(func(context.Context) bool { calls++; return calls == 2 })
	for _, want := range []int{http.StatusBadGateway, http.StatusNoContent} {
		rec := httptest.NewRecorder()
		fn(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody))
		if rec.Code != want || rec.Body.Len() != 0 ||
			rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("invalid response")
		}
	}
}
