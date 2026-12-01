package server

import (
	"crypto/sha256"
	"crypto/subtle"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/zekihan/argus/internal/config"
)

// authorize reopens each token file on every request so an atomic Secret
// replacement or a missing file takes effect for that consumer immediately.
func authorize(r *http.Request, tokens []config.AccessToken) (string, int) {
	headers := r.Header.Values("Authorization")
	hasBearer := len(headers) == 1 && strings.HasPrefix(headers[0], "Bearer ")
	var actual [sha256.Size]byte
	if hasBearer {
		actual = sha256.Sum256([]byte(strings.TrimPrefix(headers[0], "Bearer ")))
	}
	available, matches := 0, 0
	var consumer string
	for _, token := range tokens {
		expected, ok := tokenDigest(token.File)
		if ok {
			available++
			if subtle.ConstantTimeCompare(expected[:], actual[:]) == 1 && hasBearer {
				consumer = token.Name
				matches++
			}
		}
	}
	switch {
	case matches == 1:
		return consumer, http.StatusOK
	case matches > 1 || available == 0:
		return "unauthenticated", http.StatusServiceUnavailable
	default:
		return "unauthenticated", http.StatusUnauthorized
	}
}

func tokenDigest(path string) ([sha256.Size]byte, bool) {
	file, err := os.Open(path)
	if err != nil {
		return [sha256.Size]byte{}, false
	}
	defer func() { _ = file.Close() }()
	const maxTokenBytes = 4096
	data, err := io.ReadAll(io.LimitReader(file, maxTokenBytes+1))
	if err != nil || len(data) > maxTokenBytes {
		return [sha256.Size]byte{}, false
	}
	token := strings.TrimSuffix(string(data), "\n")
	if len(token) < 32 {
		return [sha256.Size]byte{}, false
	}
	for _, ch := range token {
		if ch < 33 || ch > 126 {
			return [sha256.Size]byte{}, false
		}
	}
	return sha256.Sum256([]byte(token)), true
}
