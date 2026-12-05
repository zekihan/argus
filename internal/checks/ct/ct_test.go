package ct

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/zekihan/argus/internal/checks/checktest"
	"github.com/zekihan/argus/internal/result"
	"github.com/zekihan/argus/internal/store"
)

var (
	certFlare    = hash("1")
	certKnown    = hash("2")
	certPending  = hash("3")
	certLater    = hash("4")
	certAttacker = hash("5")
	certSectigo  = hash("6")
	keyFlare     = hash("a")
	keyKnown     = hash("b")
	keyUnknown   = hash("c")
	keyLater     = hash("d")
	keyAttacker  = hash("e")
)

func TestPagingCursorAndRestart(t *testing.T) {
	f := newFixture(t, baseConfig())
	f.recordKey(keyKnown)
	f.api.pages[""] = []map[string]any{
		issuance("1", certFlare, keyFlare, letsEnc, "example.com", "*.example.com"),
		issuance("2", certKnown, keyKnown, "Sectigo", "internal.example.com"),
	}
	f.api.pages["2"] = []map[string]any{
		issuance("3", certPending, keyUnknown, "Google Trust Services", "a.b.example.com"),
	}
	c := f.mustCollect()
	requireTargets(t, c)
	if c.Results["feed"] != result.OK || c.Values["pending"] != 1 ||
		c.Values["knownKey"] != 1 || c.Values["cloudflare"] != 1 || c.Values["tracked"] != 3 {
		t.Fatalf("results=%v values=%v", c.Results, c.Values)
	}
	requirePagedAfter(t, f.api, "", "2", "3")

	// The empty page asked for an hour; a poll before then makes no request.
	f.advance(20 * time.Minute)
	f.mustCollect()
	if f.api.count() != 3 {
		t.Fatalf("requests=%d during Retry-After", f.api.count())
	}

	// After a restart the stored cursor resumes the feed: nothing is fetched
	// twice and the new issuance is not skipped.
	f.api.pages["3"] = []map[string]any{
		issuance("4", certLater, keyLater, letsEnc, "www.example.com"),
	}
	f.restart()
	f.advance(time.Minute)
	c = f.mustCollect()
	if got := f.api.requests[3].Get("after"); got != "3" || f.api.count() != 5 {
		t.Fatalf("after=%q requests=%d", got, f.api.count())
	}
	if c.Values["cloudflare"] != 2 || c.Values["pending"] != 1 {
		t.Fatalf("values=%v", c.Values)
	}

	// The unknown key outlives the grace period: GTS is an edge issuer, but
	// the name is two labels deep.
	f.advance(3 * time.Hour)
	c = f.mustCollect()
	requireTargets(t, c, certPending)
	requireResult(t, c, certPending, "key", "unknown_key")
	requireResult(t, c, certPending, "issuer", result.OK)
	requireResult(t, c, certPending, "names", "unproxied_name(a.b.example.com)")
	requireFindingValues(t, c)
}

func requireFindingValues(t *testing.T, c result.Collection) {
	t.Helper()
	item, _ := c.Find(certPending)
	notAfter := time.Date(2027, time.January, 30, 0, 0, 0, 0, time.UTC)
	if item.Values["pubkeySHA256"] != keyUnknown ||
		item.Values["issuer"] != "Google Trust Services" ||
		!slices.Equal(as[[]string](t, item.Values["dnsNames"]), []string{"a.b.example.com"}) ||
		!as[time.Time](t, item.Values["notAfter"]).Equal(notAfter) {
		t.Fatalf("values=%v", item.Values)
	}
}

func requirePagedAfter(t *testing.T, api *fakeAPI, want ...string) {
	t.Helper()
	afters := make([]string, 0, len(api.requests))
	for _, query := range api.requests {
		afters = append(afters, query.Get("after"))
		if query.Get("domain") != "example.com" || query.Get("include_subdomains") != "true" ||
			!slices.Equal(query["expand"], []string{"dns_names", "issuer"}) {
			t.Fatalf("unexpected query %v", query)
		}
	}
	if !slices.Equal(afters, want) {
		t.Fatalf("pages requested after %v", afters)
	}
}

func TestGraceRaceAndAttackerCertificate(t *testing.T) {
	f := newFixture(t, baseConfig())
	f.api.pages[""] = []map[string]any{
		// The precertificate of a cert-manager renewal, logged before the
		// certificates check has seen the new request.
		issuance("1", certPending, keyUnknown, letsEnc, "vault.int.example.com"),
		// A forged Let's Encrypt certificate for a name Cloudflare does not proxy.
		issuance("2", certAttacker, keyAttacker, letsEnc, "vpn.int.example.com", "x.example.com"),
	}
	c := f.mustCollect()
	requireTargets(t, c)
	if c.Values["pending"] != 2 {
		t.Fatalf("values=%v", c.Values)
	}

	f.advance(time.Hour)
	f.recordKey(keyUnknown)
	f.advance(2*time.Hour - time.Second)
	requireTargets(t, f.mustCollect())

	f.advance(time.Second)
	c = f.mustCollect()
	requireTargets(t, c, certAttacker)
	requireResult(t, c, certAttacker, "key", "unknown_key")
	requireResult(t, c, certAttacker, "issuer", result.OK)
	requireResult(t, c, certAttacker, "names", "unproxied_name(vpn.int.example.com, more 1)")
	if c.Values["knownKey"] != 1 {
		t.Fatalf("values=%v", c.Values)
	}

	// A finding stays failing when the key turns up later.
	f.recordKey(keyAttacker)
	f.advance(16 * time.Minute)
	c = f.mustCollect()
	requireTargets(t, c, certAttacker)
	requireResult(t, c, certAttacker, "key", "matched_after_grace")
}

func TestCloudflareRuleAndNewIssuer(t *testing.T) {
	f := newFixture(t, baseConfig())
	f.api.pages[""] = []map[string]any{
		issuance("1", hash("1"), hash("a"), "SSL.com", "www.example.com"),
		issuance(
			"2",
			hash("2"),
			hash("b"),
			"google trust services",
			"*.example.com",
			"example.com",
		),
		issuance("3", certSectigo, hash("c"), "Sectigo", "www.example.com"),
		issuance("4", hash("4"), hash("d"), letsEnc, "*.www.example.com", "a.www.example.com"),
		issuance("5", hash("5"), hash("e"), letsEnc),
		issuance("6", hash("7"), hash("f"), "Evil <CA>; x", "www.example.com"),
		// The "*.example.com" pattern is the edge's own wildcard name; it does
		// not cover the hosts under it.
		issuance("7", hash("8"), hash("9"), letsEnc, "app.example.com"),
	}
	c := f.mustCollect()
	if c.Values["cloudflare"] != 2 || c.Values["pending"] != 5 {
		t.Fatalf("values=%v", c.Values)
	}
	f.advance(3 * time.Hour)
	c = f.mustCollect()
	requireTargets(t, c, hash("4"), hash("5"), certSectigo, hash("7"), hash("8"))
	requireResult(t, c, hash("8"), "names", "unproxied_name(app.example.com)")
	requireResult(t, c, certSectigo, "issuer", "unexpected_issuer(Sectigo)")
	requireResult(t, c, certSectigo, "names", result.OK)
	requireResult(t, c, hash("4"), "names", "unproxied_name(*.www.example.com, more 1)")
	requireResult(t, c, hash("5"), "names", "no_names")
	requireResult(t, c, hash("7"), "issuer", "unexpected_issuer(Evil _CA__ x)")
}

func TestAcknowledgementAndExpiry(t *testing.T) {
	cfg := baseConfig()
	f := newFixture(t, cfg)
	short := issuance("2", hash("2"), hash("b"), "Sectigo", "www.example.com")
	short["not_after"] = start.Add(5 * time.Hour).Format(time.RFC3339)
	expired := issuance("3", hash("3"), hash("c"), "Sectigo", "www.example.com")
	expired["not_after"] = start.Add(-time.Hour).Format(time.RFC3339)
	f.api.pages[""] = []map[string]any{
		issuance("1", certSectigo, hash("a"), "Sectigo", "www.example.com"), short, expired,
	}
	c := f.mustCollect()
	if c.Values["tracked"] != 2 {
		t.Fatalf("an expired issuance was tracked: %v", c.Values)
	}
	f.advance(3 * time.Hour)
	requireTargets(t, f.mustCollect(), hash("2"), certSectigo)

	cfg.Acknowledged = []string{certSectigo}
	f.cfg = cfg
	f.restart()
	f.advance(3 * time.Hour)
	c = f.mustCollect()
	requireTargets(t, c)
	if c.Values["acknowledged"] != 1 || c.Values["tracked"] != 1 {
		t.Fatalf("values=%v", c.Values)
	}
	rows, err := f.db.CTIssuances(t.Context(), start)
	if err != nil || len(rows) != 1 || rows[0].CertSHA256 != certSectigo {
		t.Fatalf("the expired issuance was not pruned: %v %v", rows, err)
	}
}

func TestAPIErrorsFailClosed(t *testing.T) {
	for _, tc := range []struct {
		name, code string
		respond    func(w http.ResponseWriter)
	}{
		{"server error", apiError, func(w http.ResponseWriter) {
			http.Error(w, `{"code":"internal_error","message":"`+leak+`"}`, http.StatusInternalServerError)
		}},
		{"unauthorized", unauthorized, func(w http.ResponseWriter) {
			http.Error(w, `{"code":"bad_credentials","message":"`+leak+`"}`, http.StatusUnauthorized)
		}},
		{"redirect", apiError, func(w http.ResponseWriter) {
			w.Header().Set("Location", "https://elsewhere.example/")
			w.WriteHeader(http.StatusFound)
		}},
		{"invalid json", invalidResponse, func(w http.ResponseWriter) {
			fmt.Fprint(w, `{"not":"a list"}`)
		}},
		{"malformed issuance", invalidResponse, func(w http.ResponseWriter) {
			fmt.Fprint(w, `[{"id":"1","cert_sha256":"`+leak+`","pubkey_sha256":"`+hash("a")+`",
				"dns_names":[],"issuer":{"friendly_name":"x"},
				"not_before":"2026-11-01T00:00:00Z","not_after":"2027-01-30T00:00:00Z"}]`)
		}},
		{"missing issuer", invalidResponse, func(w http.ResponseWriter) {
			fmt.Fprint(w, `[{"id":"1","cert_sha256":"`+hash("1")+`","pubkey_sha256":"`+hash("a")+`",
				"dns_names":[],"not_before":"2026-11-01T00:00:00Z","not_after":"2027-01-30T00:00:00Z"}]`)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, baseConfig())
			f.api.respond = func(w http.ResponseWriter) bool {
				tc.respond(w)
				return true
			}
			_, err := f.collect()
			requireCode(t, err, tc.code)
			cursor, err := f.db.CTCursor(t.Context(), "example.com")
			if err != nil || cursor != (store.CTCursor{}) {
				t.Fatalf("a failed page moved the cursor: %+v %v", cursor, err)
			}
		})
	}
}

func TestUnreachableAPI(t *testing.T) {
	f := newFixture(t, baseConfig())
	f.server.Close()
	_, err := f.collect()
	requireCode(t, err, apiUnreachable)
}

func TestRateLimitHonorsRetryAfterAndBoundsStaleness(t *testing.T) {
	f := newFixture(t, baseConfig())
	f.api.respond = func(w http.ResponseWriter) bool {
		w.Header().Set("Retry-After", "1200")
		http.Error(w, `{"code":"rate_limited","message":"`+leak+`"}`, http.StatusTooManyRequests)
		return true
	}
	c := f.mustCollect()
	if c.Results["feed"] != result.OK ||
		!as[time.Time](t, c.Values["rateLimitedUntil"]).Equal(start.Add(20*time.Minute)) {
		t.Fatalf("results=%v values=%v", c.Results, c.Values)
	}
	f.advance(19 * time.Minute)
	f.mustCollect()
	if f.api.count() != 1 {
		t.Fatalf("requested during Retry-After: %d", f.api.count())
	}
	f.advance(time.Minute)
	f.mustCollect()
	if f.api.count() != 2 {
		t.Fatalf("no request after Retry-After: %d", f.api.count())
	}

	// A rate limit given in the error body, with no Retry-After, backs off.
	f.api.respond = func(w http.ResponseWriter) bool {
		http.Error(w, `{"code":"rate_limited"}`, http.StatusBadRequest)
		return true
	}
	f.advance(20 * time.Minute)
	c = f.mustCollect()
	if !as[time.Time](t, c.Values["rateLimitedUntil"]).Equal(f.now.Add(limitBackoff)) {
		t.Fatalf("values=%v", c.Values)
	}
	f.advance(3*time.Hour + 30*time.Minute)
	c = f.mustCollect()
	if c.Results["feed"] != "rate_limited(example.com, age 4h10m, max 4h0m)" {
		t.Fatalf("feed=%q", c.Results["feed"])
	}

	// Recovery syncs the feed again.
	f.api.respond = nil
	f.advance(time.Hour)
	if c = f.mustCollect(); c.Results["feed"] != result.OK {
		t.Fatalf("feed=%q", c.Results["feed"])
	}
}

func TestFeedStaleness(t *testing.T) {
	cfg := baseConfig()
	cfg.MaxPagesPerPoll = 1
	f := newFixture(t, cfg)
	// A feed that never ends within one page per poll.
	f.api.respond = func(w http.ResponseWriter) bool {
		// The handler holds the fixture lock.
		next := strconv.Itoa(len(f.api.requests))
		fmt.Fprintf(w, `[{"id":%q,"cert_sha256":%q,"pubkey_sha256":%q,"dns_names":["example.com"],
			"issuer":{"friendly_name":"SSL.com"},"not_before":"2026-11-01T00:00:00Z",
			"not_after":"2027-01-30T00:00:00Z"}]`, next, hash("1"), hash("a"))
		return true
	}
	for range 16 {
		if c := f.mustCollect(); c.Results["feed"] != result.OK {
			t.Fatalf("feed=%q at %s", c.Results["feed"], f.now)
		}
		f.advance(15 * time.Minute)
	}
	f.advance(time.Minute)
	c := f.mustCollect()
	if c.Results["feed"] != "not_synced(example.com, age 4h1m, max 4h0m)" {
		t.Fatalf("feed=%q", c.Results["feed"])
	}

	// Synced, then the API asks for a day's pause: the feed goes stale.
	f.api.respond = func(w http.ResponseWriter) bool {
		w.Header().Set("Retry-After", "86400")
		fmt.Fprint(w, `[]`)
		return true
	}
	f.advance(15 * time.Minute)
	if c = f.mustCollect(); c.Results["feed"] != result.OK {
		t.Fatalf("feed=%q", c.Results["feed"])
	}
	synced := f.now
	f.advance(4*time.Hour + time.Minute)
	c = f.mustCollect()
	if c.Results["feed"] != "stale(example.com, age 4h1m, max 4h0m)" {
		t.Fatalf("feed=%q", c.Results["feed"])
	}
	domains := as[map[string]any](t, c.Values["domains"])
	if !as[time.Time](t, as[map[string]any](t, domains["example.com"])["syncedAt"]).Equal(synced) {
		t.Fatalf("domains=%v", domains)
	}
}

func TestAPIToken(t *testing.T) {
	cfg := baseConfig()
	cfg.APITokenFile = filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(cfg.APITokenFile, []byte("123_example-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f := newFixture(t, cfg)
	f.mustCollect()
	if f.api.auth[0] != "Bearer 123_example-key" {
		t.Fatalf("authorization=%q", f.api.auth[0])
	}
	if err := os.WriteFile(cfg.APITokenFile, []byte("not a token"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.restart()
	_, err := f.collect()
	requireCode(t, err, "token_unavailable")

	plain := newFixture(t, baseConfig())
	plain.mustCollect()
	if plain.api.auth[0] != "" {
		t.Fatalf("authorization=%q without a token", plain.api.auth[0])
	}
}

func TestRunnerHygiene(t *testing.T) {
	f := newFixture(t, baseConfig())
	forged := issuance("1", certAttacker, keyAttacker, "Issuer "+leak[:4], "evil\"<x>.example.com")
	as[map[string]any](t, forged["issuer"])["name"] = leak
	f.api.pages[""] = []map[string]any{forged}
	f.mustCollect()
	f.advance(3 * time.Hour)
	h := checktest.New(f.check, f.now).Refresh(t)
	code, envelope := h.Get(t, Route+"/"+certAttacker)
	if code != http.StatusServiceUnavailable ||
		envelope.Results["names"] != "unproxied_name(evil__x_.example.com)" {
		t.Fatalf("%d %+v", code, envelope)
	}
	h.NoLeak(t, leak)

	f.api.respond = func(w http.ResponseWriter) bool {
		http.Error(w, leak, http.StatusBadGateway)
		return true
	}
	f.check.nextRequest = map[string]time.Time{}
	h = checktest.New(f.check, f.now.Add(time.Hour)).Refresh(t)
	_, aggregate := h.Get(t, Route)
	if aggregate.Results["collection"] != apiError {
		t.Fatalf("%+v", aggregate)
	}
	h.NoLeak(t, leak)
}
