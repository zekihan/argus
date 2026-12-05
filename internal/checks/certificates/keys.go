package certificates

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"slices"
	"time"

	"github.com/zekihan/argus/internal/kube"
)

// KeyRecorder persists the public keys cert-manager requested or holds, for
// the ct check. Nil disables recording (argus once, or no store).
type KeyRecorder interface {
	RecordCTKeys(ctx context.Context, keys []string, at time.Time) error
}

// keyRefresh is how often an already recorded key's last-seen time is renewed.
const keyRefresh = 24 * time.Hour

// RequestKeys returns the SubjectPublicKeyInfo SHA-256 of every approved CSR
// whose signature verifies, and of every issued leaf certificate, sorted and
// deduplicated. The CSR is known before the certificate authority logs the
// precertificate, which narrows the ct check's race with issuance. A denied
// or unapproved request contributes only a certificate that was issued.
func RequestKeys(requests []CertificateRequest) []string {
	var keys []string
	for i := range requests {
		request := &requests[i]
		conditions := request.Status.Conditions
		if kube.ConditionTrue(conditions, "Approved") &&
			!kube.ConditionTrue(conditions, "Denied") {
			if key, ok := csrKey(request.Spec.Request); ok {
				keys = append(keys, key)
			}
		}
		if key, ok := leafKey(request.Status.Certificate); ok {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	return slices.Compact(keys)
}

func decodePEM(encoded, kind string) []byte {
	if encoded == "" {
		return nil
	}
	data, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if err != nil {
		return nil
	}
	block, _ := pem.Decode(data)
	if block == nil || block.Type != kind {
		return nil
	}
	return block.Bytes
}

func csrKey(encoded string) (string, bool) {
	der := decodePEM(encoded, "CERTIFICATE REQUEST")
	if der == nil {
		return "", false
	}
	csr, err := x509.ParseCertificateRequest(der)
	if err != nil || csr.CheckSignature() != nil {
		return "", false
	}
	return spkiHash(csr.RawSubjectPublicKeyInfo), true
}

func leafKey(encoded string) (string, bool) {
	der := decodePEM(encoded, "CERTIFICATE")
	if der == nil {
		return "", false
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return "", false
	}
	return spkiHash(cert.RawSubjectPublicKeyInfo), true
}

func spkiHash(spki []byte) string {
	sum := sha256.Sum256(spki)
	return hex.EncodeToString(sum[:])
}

// recordKeys writes keys not recorded in the last day. A failed write keeps
// them pending for the next sample; the store reports the failure itself and
// the ct check fails closed on any key it has not seen.
func (r *Renewals) recordKeys(ctx context.Context, requests []CertificateRequest, now time.Time) {
	if r.keys == nil {
		return
	}
	keys := RequestKeys(requests)
	current := make(map[string]time.Time, len(keys))
	var pending []string
	for _, key := range keys {
		at, ok := r.recorded[key]
		if !ok || now.Sub(at) >= keyRefresh || now.Before(at) {
			pending = append(pending, key)
			continue
		}
		current[key] = at
	}
	// Only keys still listed are remembered, so the map never outgrows the
	// requests cert-manager retains.
	if len(pending) != 0 && r.keys.RecordCTKeys(ctx, pending, now) == nil {
		for _, key := range pending {
			current[key] = now
		}
	}
	r.recorded = current
}
