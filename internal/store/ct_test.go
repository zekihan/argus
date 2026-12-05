package store

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

var ctAt = time.Date(2026, time.December, 1, 12, 0, 0, 0, time.UTC)

func ctHash(seed string) string { return strings.Repeat(seed, 64) }

// seedCT stores two issuances, a key, a sync and a flag, then reopens the
// store. The caller closes it.
func seedCT(t *testing.T) *Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), "argus.db")
	db := openTestStore(t, path, false)
	if cursor, err := db.CTCursor(t.Context(), "example.com"); err != nil ||
		cursor != (CTCursor{}) {
		t.Fatal(cursor, err)
	}
	page := []CTIssuance{
		{
			CertSHA256: ctHash("1"), ID: "10", PubkeySHA256: ctHash("a"), Issuer: "Sectigo",
			DNSNames: []string{"www.example.com"}, NotBefore: ctAt.Add(-time.Hour),
			NotAfter: ctAt.Add(2 * time.Hour),
		},
		{
			CertSHA256: ctHash("2"), ID: "11", PubkeySHA256: ctHash("b"), Issuer: "Let's Encrypt",
			DNSNames: []string{}, NotBefore: ctAt, NotAfter: ctAt.Add(90 * 24 * time.Hour),
		},
	}
	steps := []func() error{
		func() error { return db.CTRecordPage(t.Context(), "example.com", page, "11", ctAt) },
		// A repeated page keeps the first discovery time.
		func() error {
			return db.CTRecordPage(t.Context(), "example.com", page[:1], "11", ctAt.Add(time.Hour))
		},
		func() error { return db.RecordCTKeys(t.Context(), []string{ctHash("b")}, ctAt) },
		func() error { return db.CTSynced(t.Context(), "example.com", ctAt.Add(time.Minute)) },
		func() error { return db.CTSettle(t.Context(), []string{ctHash("1")}, ctAt.Add(time.Hour)) },
	}
	for _, step := range steps {
		if err := step(); err != nil {
			t.Fatal(err)
		}
	}
	closeTestStore(t, db)
	return openTestStore(t, path, false)
}

func TestCTCursorSurvivesReopen(t *testing.T) {
	db := seedCT(t)
	defer closeTestStore(t, db)
	cursor, err := db.CTCursor(t.Context(), "example.com")
	if err != nil || cursor.After != "11" || !cursor.CreatedAt.Equal(ctAt) ||
		!cursor.SyncedAt.Equal(ctAt.Add(time.Minute)) {
		t.Fatal(cursor, err)
	}
}

func TestCTIssuancesKeepDiscoveryFlagAndKey(t *testing.T) {
	db := seedCT(t)
	defer closeTestStore(t, db)
	rows, err := db.CTIssuances(t.Context(), ctAt.Add(time.Hour))
	if err != nil || len(rows) != 2 {
		t.Fatal(rows, err)
	}
	first, second := rows[0], rows[1]
	if first.CertSHA256 != ctHash("1") || first.KnownKey || !first.DiscoveredAt.Equal(ctAt) ||
		!first.FlaggedAt.Equal(ctAt.Add(time.Hour)) || first.Domain != "example.com" ||
		!slices.Equal(first.DNSNames, []string{"www.example.com"}) ||
		!first.NotAfter.Equal(ctAt.Add(2*time.Hour)) {
		t.Fatalf("%+v", first)
	}
	if !second.KnownKey || !second.FlaggedAt.IsZero() || second.Issuer != "Let's Encrypt" ||
		len(second.DNSNames) != 0 {
		t.Fatalf("%+v", second)
	}
}

func TestCTSettleDropsExpired(t *testing.T) {
	db := seedCT(t)
	defer closeTestStore(t, db)
	if err := db.CTSettle(t.Context(), nil, ctAt.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	rows, err := db.CTIssuances(t.Context(), ctAt)
	if err != nil || len(rows) != 1 || rows[0].CertSHA256 != ctHash("2") {
		t.Fatal(rows, err)
	}
}

func TestCTKeysKeepTheirFirstSighting(t *testing.T) {
	db := openTestStore(t, filepath.Join(t.TempDir(), "argus.db"), false)
	defer closeTestStore(t, db)
	for _, when := range []time.Time{ctAt, ctAt.Add(48 * time.Hour)} {
		if err := db.RecordCTKeys(t.Context(), []string{ctHash("c")}, when); err != nil {
			t.Fatal(err)
		}
	}
	var first, last int64
	if err := db.reader.QueryRowContext(t.Context(),
		`SELECT first_seen_at, last_seen_at FROM ct_keys WHERE pubkey_sha256 = ?`, ctHash("c"),
	).Scan(&first, &last); err != nil || first != ctAt.UnixNano() ||
		last != ctAt.Add(48*time.Hour).UnixNano() {
		t.Fatal(first, last, err)
	}
	if err := db.RecordCTKeys(t.Context(), nil, ctAt); err != nil {
		t.Fatal(err)
	}
}
