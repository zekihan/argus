// Package keypolicy holds the post-quantum migration's interim key profile.
package keypolicy

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/x509"
)

// Interim is the profile name configuration uses for Meets.
const Interim = "interim"

// Meets reports whether a certificate key meets the interim profile: P-384,
// P-521, RSA of at least 4096 bits, or ML-DSA.
func Meets(cert *x509.Certificate) bool {
	switch key := cert.PublicKey.(type) {
	case *ecdsa.PublicKey:
		return key.Curve == elliptic.P384() || key.Curve == elliptic.P521()
	case *rsa.PublicKey:
		return key.N.BitLen() >= 4096
	default:
		return cert.PublicKeyAlgorithm == x509.MLDSA
	}
}
