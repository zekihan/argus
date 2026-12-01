package probe

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zekihan/argus/internal/result"
)

func TestRDAPProbe(t *testing.T) {
	const fixtureMarker = "rdap-fixture-secret"
	var calls atomic.Int32
	server, ca := tlsFixture(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		calls.Add(1)
		serveRDAPFixture(w, req, fixtureMarker)
	}), nil, false)
	for _, tc := range []struct{ name, connect, expiry, registry, nameservers string }{
		{"ok", result.OK, result.OK, result.OK, result.OK},
		{"status", "unexpected_status(403)", result.NA, result.NA, result.NA},
		{"redirect", "unexpected_status(302)", result.NA, result.NA, result.NA},
		{"bad-response", codeInvalid, result.NA, result.NA, result.NA},
		{"mismatch", "domain_mismatch", result.NA, result.NA, result.NA},
		{"missing", result.OK, codeMissing, codeMissing, codeMissing},
		{"invalid", result.OK, codeMissing, codeInvalid, codeInvalid},
		{"negative", result.OK, "expires_soon", "bad_status(server-hold)", codeMismatch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probe, err := NewDomain(DomainConfig{
				Domain: tc.name + ".example", BaseURL: server.URL + "/base/", CAFile: ca,
				Nameservers: []string{"ns.example"}, MinDays: 14,
			}, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			got := executeProbe(t, probe)
			if strings.Contains(fmt.Sprint(got), fixtureMarker) {
				t.Fatal("RDAP response data in result")
			}
			if tc.expiry == "expires_soon" {
				got[dimExpiry] = result.ReasonCode(got[dimExpiry])
			}
			expectDimensions(t, got, map[string]string{
				dimConnect:     tc.connect,
				dimExpiry:      tc.expiry,
				dimRegistry:    tc.registry,
				dimNameservers: tc.nameservers,
			})
		})
	}
	if count := calls.Load(); count != 8 {
		t.Errorf("RDAP request count = %d, want 8", count)
	}
}

func serveRDAPFixture(w http.ResponseWriter, req *http.Request, fixtureMarker string) {
	name, ok := strings.CutPrefix(req.URL.Path, "/base/domain/")
	if !ok || req.Header.Get("Accept") != "application/rdap+json" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/rdap+json")
	var body map[string]any
	switch name {
	case "status.example":
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, fixtureMarker)
		return
	case "redirect.example":
		w.Header().Set("Location", "/base/domain/ok.example")
		w.WriteHeader(http.StatusFound)
		return
	case "bad-response.example":
		_, _ = io.WriteString(w, fixtureMarker)
		return
	case "mismatch.example":
		body = map[string]any{"ldhName": fixtureMarker}
	case "missing.example":
		body = map[string]any{"ldhName": name}
	case "invalid.example":
		body = rdapBody(name, "", fixtureMarker, "!!")
	default:
		date := time.Now().Add(60 * day)
		registry, ns := "active", "NS.EXAMPLE."
		if name == "negative.example" {
			date, registry, ns = time.Now().Add(day), "server hold", fixtureMarker+".example"
		}
		body = rdapBody(strings.ToUpper(name), registry, date.Format(time.RFC3339), ns)
	}
	if err := json.NewEncoder(w).Encode(body); err != nil {
		http.Error(w, "fixture encoding failed", http.StatusInternalServerError)
	}
}

func rdapBody(domain, status, expiration, nameserver string) map[string]any {
	return map[string]any{
		"ldhName":     domain,
		"status":      []string{status},
		"events":      []map[string]string{{"eventAction": "expiration", "eventDate": expiration}},
		"nameservers": []map[string]string{{"ldhName": nameserver}},
	}
}
