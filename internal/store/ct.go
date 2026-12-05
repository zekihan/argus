package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// maxCTIssuances bounds one read of the tracked issuances. A larger set fails
// closed instead of being evaluated partially.
const maxCTIssuances = 10000

var errCTOverflow = errors.New("store: ct_overflow")

// CTCursor is the Certificate Transparency feed position of one domain.
type CTCursor struct {
	// After is the id of the last issuance stored; empty before the first page.
	After string
	// CreatedAt is when the first page was stored.
	CreatedAt time.Time
	// SyncedAt is when a poll last reached the end of the feed.
	SyncedAt time.Time
}

// CTIssuance is one unexpired issuance the ct check tracks.
type CTIssuance struct {
	CertSHA256   string
	ID           string
	Domain       string
	PubkeySHA256 string
	Issuer       string
	DNSNames     []string
	NotBefore    time.Time
	NotAfter     time.Time
	DiscoveredAt time.Time
	// FlaggedAt is when the issuance first failed; zero while it never has.
	FlaggedAt time.Time
	// KnownKey reports whether cert-manager holds or held its public key.
	KnownKey bool
}

// RecordCTKeys stores the SPKI SHA-256 of public keys cert-manager requested
// or holds. Keys are kept after their certificates rotate, so a renewal
// matches even when its Secret has moved on.
func (s *Store) RecordCTKeys(ctx context.Context, keys []string, at time.Time) error {
	if len(keys) == 0 {
		return nil
	}
	return s.write(ctx, "ct_keys", func(tx *sql.Tx) error {
		for _, key := range keys {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO ct_keys (pubkey_sha256, first_seen_at, last_seen_at) VALUES (?, ?, ?)
				ON CONFLICT (pubkey_sha256) DO UPDATE SET last_seen_at = excluded.last_seen_at`,
				key, at.UnixNano(), at.UnixNano(),
			); err != nil {
				return err
			}
		}
		return nil
	})
}

// CTCursor reads a domain's feed position. A domain never polled has a zero cursor.
func (s *Store) CTCursor(ctx context.Context, domain string) (CTCursor, error) {
	var cursor CTCursor
	var created int64
	var synced sql.NullInt64
	err := s.reader.QueryRowContext(ctx,
		`SELECT after_id, created_at, synced_at FROM ct_cursors WHERE domain = ?`, domain,
	).Scan(&cursor.After, &created, &synced)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return CTCursor{}, nil
	case err != nil:
		return CTCursor{}, errRead
	}
	cursor.CreatedAt = fromNS(created)
	if synced.Valid {
		cursor.SyncedAt = fromNS(synced.Int64)
	}
	return cursor, nil
}

// CTRecordPage stores one page of issuances and advances the domain's cursor
// in the same transaction, so a failed write re-reads the page and a restart
// neither skips nor repeats it. An issuance already stored keeps its first
// discovery time.
func (s *Store) CTRecordPage(
	ctx context.Context, domain string, page []CTIssuance, after string, at time.Time,
) error {
	return s.write(ctx, "ct", func(tx *sql.Tx) error {
		for _, issuance := range page {
			names, err := json.Marshal(issuance.DNSNames)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO ct_issuances (
					cert_sha256, issuance_id, domain, pubkey_sha256, issuer, dns_names,
					not_before, not_after, discovered_at
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (cert_sha256) DO NOTHING`,
				issuance.CertSHA256, issuance.ID, domain, issuance.PubkeySHA256, issuance.Issuer,
				string(names), issuance.NotBefore.UnixNano(), issuance.NotAfter.UnixNano(),
				at.UnixNano(),
			); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx,
			`INSERT INTO ct_cursors (domain, after_id, created_at) VALUES (?, ?, ?)
			ON CONFLICT (domain) DO UPDATE SET after_id = excluded.after_id`,
			domain, after, at.UnixNano(),
		)
		return err
	})
}

// CTSynced records that a poll of the domain reached the end of the feed.
func (s *Store) CTSynced(ctx context.Context, domain string, at time.Time) error {
	return s.write(ctx, "ct", func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO ct_cursors (domain, after_id, created_at, synced_at) VALUES (?, '', ?, ?)
			ON CONFLICT (domain) DO UPDATE SET synced_at = excluded.synced_at`,
			domain, at.UnixNano(), at.UnixNano(),
		)
		return err
	})
}

// CTIssuances lists the issuances still valid at now, ordered by certificate hash.
func (s *Store) CTIssuances(ctx context.Context, now time.Time) ([]CTIssuance, error) {
	rows, err := s.reader.QueryContext(ctx, `SELECT
			i.cert_sha256, i.issuance_id, i.domain, i.pubkey_sha256, i.issuer, i.dns_names,
			i.not_before, i.not_after, i.discovered_at, i.flagged_at,
			EXISTS (SELECT 1 FROM ct_keys AS k WHERE k.pubkey_sha256 = i.pubkey_sha256)
		FROM ct_issuances AS i WHERE i.not_after > ? ORDER BY i.cert_sha256 LIMIT ?`,
		now.UnixNano(), maxCTIssuances+1,
	)
	if err != nil {
		return nil, errRead
	}
	defer func() { _ = rows.Close() }()
	var out []CTIssuance
	for rows.Next() {
		var issuance CTIssuance
		var names string
		var notBefore, notAfter, discovered int64
		var flagged sql.NullInt64
		if err := rows.Scan(
			&issuance.CertSHA256, &issuance.ID, &issuance.Domain, &issuance.PubkeySHA256,
			&issuance.Issuer, &names, &notBefore, &notAfter, &discovered, &flagged,
			&issuance.KnownKey,
		); err != nil {
			return nil, errRead
		}
		if err := json.Unmarshal([]byte(names), &issuance.DNSNames); err != nil {
			return nil, errRead
		}
		issuance.NotBefore, issuance.NotAfter = fromNS(notBefore), fromNS(notAfter)
		issuance.DiscoveredAt = fromNS(discovered)
		if flagged.Valid {
			issuance.FlaggedAt = fromNS(flagged.Int64)
		}
		out = append(out, issuance)
	}
	if rows.Err() != nil {
		return nil, errRead
	}
	if len(out) > maxCTIssuances {
		return nil, errCTOverflow
	}
	return out, nil
}

// CTSettle marks issuances that started failing and drops expired ones. A
// flagged issuance stays failing until it expires or is acknowledged.
func (s *Store) CTSettle(ctx context.Context, flag []string, now time.Time) error {
	return s.write(ctx, "ct", func(tx *sql.Tx) error {
		for _, cert := range flag {
			if _, err := tx.ExecContext(
				ctx,
				`UPDATE ct_issuances SET flagged_at = ? WHERE cert_sha256 = ? AND flagged_at IS NULL`,
				now.UnixNano(),
				cert,
			); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx,
			`DELETE FROM ct_issuances WHERE not_after <= ?`, now.UnixNano(),
		)
		return err
	})
}
