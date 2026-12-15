package certificates

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"math/big"
	"slices"
	"testing"
	"time"

	"github.com/zekihan/argus/internal/config"
	"github.com/zekihan/argus/internal/keypolicy"
	"github.com/zekihan/argus/internal/kube"
)

type keyMaterial struct {
	csr, cert, spki string
}

func newKeyMaterial(t *testing.T) keyMaterial {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	csr, err := x509.CreateCertificateRequest(rand.Reader,
		&x509.CertificateRequest{DNSNames: []string{"www.example.com"}}, key)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "www.example.com"},
		NotBefore: monitorNow, NotAfter: monitorNow.Add(90 * 24 * time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	spki, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(spki)
	encode := func(kind string, der []byte, extra ...byte) string {
		data := pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der})
		return base64.StdEncoding.EncodeToString(append(data, extra...))
	}
	return keyMaterial{
		csr:  encode("CERTIFICATE REQUEST", csr),
		cert: encode("CERTIFICATE", der, []byte("-----BEGIN CERTIFICATE-----\nchain\n")...),
		spki: hex.EncodeToString(sum[:]),
	}
}

func request(csr, cert string, conditions ...string) CertificateRequest {
	var r CertificateRequest
	r.Spec.Request, r.Status.Certificate = csr, cert
	for _, condition := range conditions {
		r.Status.Conditions = append(
			r.Status.Conditions,
			kube.Condition{Type: condition, Status: "True"},
		)
	}
	return r
}

func TestRequestKeys(t *testing.T) {
	approved, pending, denied, issued := newKeyMaterial(t), newKeyMaterial(t), newKeyMaterial(t),
		newKeyMaterial(t)
	tampered := newKeyMaterial(t)
	raw, err := base64.StdEncoding.DecodeString(tampered.csr)
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(raw)
	block.Bytes[len(block.Bytes)-1] ^= 0xff
	tampered.csr = base64.StdEncoding.EncodeToString(pem.EncodeToMemory(block))

	keys := RequestKeys([]CertificateRequest{
		request(approved.csr, "", "Approved"),
		request(approved.csr, approved.cert, "Approved", "Ready"),
		request(pending.csr, ""),
		request(denied.csr, "", "Approved", "Denied"),
		request(tampered.csr, "", "Approved"),
		request("", issued.cert),
		request("not base64", "bm90IHBlbQ==", "Approved"),
	})
	want := []string{approved.spki, issued.spki}
	slices.Sort(want)
	if !slices.Equal(keys, want) {
		t.Fatalf("keys=%v, want %v", keys, want)
	}
}

type recorder struct {
	calls [][]string
	err   error
}

func (r *recorder) RecordCTKeys(_ context.Context, keys []string, _ time.Time) error {
	r.calls = append(r.calls, keys)
	return r.err
}

func TestCollectRecordsKeysOnceADay(t *testing.T) {
	first, second := newKeyMaterial(t), newKeyMaterial(t)
	api := &renewalsAPI{sample: Sample{Requests: []CertificateRequest{
		request(first.csr, first.cert, "Approved", "Ready"),
	}}}
	keys := &recorder{err: errors.New("store: unpersisted")}
	check := NewRenewals(renewalsConfig(), api, keys)
	at := monitorNow
	collect := func() {
		t.Helper()
		if _, err := check.Collect(t.Context(), func() time.Time { return at }); err != nil {
			t.Fatal(err)
		}
	}
	collect()
	keys.err = nil
	collect()
	collect()
	api.sample.Requests = append(api.sample.Requests, request(second.csr, "", "Approved"))
	at = at.Add(time.Hour)
	collect()
	at = at.Add(24 * time.Hour)
	collect()
	want := [][]string{{first.spki}, {first.spki}, {second.spki}, sortedPair(first, second)}
	if len(keys.calls) != len(want) {
		t.Fatalf("calls=%v", keys.calls)
	}
	for i := range want {
		if !slices.Equal(keys.calls[i], want[i]) {
			t.Fatalf("call %d=%v, want %v", i, keys.calls[i], want[i])
		}
	}
}

func sortedPair(a, b keyMaterial) []string {
	out := []string{a.spki, b.spki}
	slices.Sort(out)
	return out
}

func TestNoRecorderRecordsNothing(t *testing.T) {
	material := newKeyMaterial(t)
	api := &renewalsAPI{sample: Sample{Requests: []CertificateRequest{
		request(material.csr, material.cert, "Approved"),
	}}}
	if _, err := NewRenewals(renewalsConfig(), api, nil).
		Collect(t.Context(), func() time.Time { return monitorNow }); err != nil {
		t.Fatal(err)
	}
}

// leafCertificate is a base64 PEM certificate with a key on curve.
func leafCertificate(t *testing.T, curve elliptic.Curve) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(curve, rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "www.example.com"},
		NotBefore: monitorNow, NotAfter: monitorNow.Add(90 * 24 * time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
	)
}

func TestKeyPolicy(t *testing.T) {
	cert := decode[Certificate](t, siteJSON)
	issued := func(certificate string) CertificateRequest {
		r := decode[CertificateRequest](t, `{"metadata":{"namespace":"web",
			"annotations":{"cert-manager.io/certificate-revision":"1"},
			"ownerReferences":[{"kind":"Certificate","uid":"site-uid","controller":true}]}}`)
		r.Status.Certificate = certificate
		return r
	}
	strong, weak := leafCertificate(t, elliptic.P384()), leafCertificate(t, elliptic.P256())
	cfg := renewalsConfig()
	cfg.KeyPolicy = keypolicy.Interim
	for _, tc := range []struct {
		name       string
		requests   []CertificateRequest
		exceptions []config.NamespacedName
		want       string
	}{
		{"P-384", []CertificateRequest{issued(strong)}, nil, "ok"},
		{"P-256", []CertificateRequest{issued(weak)}, nil, "weak_key"},
		{"not issued", nil, nil, "n/a"},
		{"pending request", []CertificateRequest{issued("")}, nil, "n/a"},
		{"exception", []CertificateRequest{issued(weak)}, []config.NamespacedName{{Namespace: "web", Name: "site"}}, "n/a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := cfg
			c.KeyExceptions = tc.exceptions
			collection := NewRenewals(c, nil, nil).
				Evaluate(Sample{Certificates: []Certificate{cert}, Requests: tc.requests}, monitorNow)
			if !slices.Contains(collection.Dimensions, "key") {
				t.Fatal("key dimension missing", collection.Dimensions)
			}
			if got := collection.Items[0].Results["key"]; got != tc.want {
				t.Fatalf("key = %q, want %q", got, tc.want)
			}
		})
	}
	off := NewRenewals(renewalsConfig(), nil, nil).
		Evaluate(Sample{Certificates: []Certificate{cert}, Requests: []CertificateRequest{issued(weak)}}, monitorNow)
	_, present := off.Items[0].Results["key"]
	if present || slices.Contains(off.Dimensions, "key") {
		t.Fatal("key judged without a policy", off.Dimensions)
	}
}
