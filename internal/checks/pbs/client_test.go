package pbs

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zekihan/argus/internal/config"
	"github.com/zekihan/argus/internal/runner"
)

const tokenValue = "argus@pbs!homelab-argus-2026-11:super-secret-value" //nolint:gosec // Synthetic test token, never leaves fixtures.

func testCert(t *testing.T) ([]byte, tls.Certificate, string) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "pbs-ca"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, KeyUsage: x509.KeyUsageCertSign, BasicConstraintsValid: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTpl, caTpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leafTpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "pbs"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTpl, caTpl, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(leafDER)
	return caPEM,
		tls.Certificate{
			Certificate: [][]byte{leafDER},
			PrivateKey:  leafKey,
		},
		hex.EncodeToString(sum[:])
}

func tokenFile(t *testing.T, value string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte(value+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func serve(t *testing.T, leaf tls.Certificate, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewUnstartedServer(handler)
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{leaf}}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv
}

func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &buf
}

// servePBS serves the datastore and groups endpoints, capturing the token.
func servePBS(t *testing.T, leaf tls.Certificate) (*httptest.Server, *string) {
	t.Helper()
	seenValue := ""
	seen := &seenValue
	srv := serve(t, leaf, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.User != nil || r.URL.RawQuery != "" {
			t.Errorf("token leaked into the URL: %s", r.URL.String())
		}
		*seen = r.Header.Get("Authorization")
		if strings.Contains(*seen, tokenValue) && r.URL.Path != "/api2/json/admin/datastore" &&
			r.URL.Path != "/api2/json/admin/verify" &&
			!strings.HasSuffix(r.URL.Path, "/groups") &&
			!strings.HasSuffix(r.URL.Path, "/snapshots") {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = ioWrite(w, *seen)
			return
		}
		switch r.URL.Path {
		case "/api2/json/admin/datastore":
			_, _ = ioWrite(w, `{"data":[{"store":"truenas"}]}`)
		case "/api2/json/admin/datastore/truenas/groups":
			_, _ = ioWrite(
				w,
				`{"data":[{"backup-type":"vm","backup-id":"100","last-backup":1700000000,"comment":"web"}]}`,
			)
		case "/api2/json/admin/datastore/truenas/snapshots":
			_, _ = ioWrite(w, snapshotsFixture)
		case "/api2/json/admin/verify":
			_, _ = ioWrite(w, verifyFixture)
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = ioWrite(w, *seen)
		}
	})
	return srv, seen
}

func TestGroupsUsesTheTokenAndNeverLogsIt(t *testing.T) {
	caPEM, leaf, fingerprint := testCert(t)
	logs := captureLogs(t)
	srv, seen := servePBS(t, leaf)
	dir := t.TempDir()
	caFile := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(caFile, caPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.PBS{
		URL:         srv.URL,
		TokenFile:   tokenFile(t, tokenValue),
		CAFile:      caFile,
		Fingerprint: fingerprint,
	}
	api, err := NewAPI(cfg)
	if err != nil {
		t.Fatal(err)
	}
	groups, err := api.Groups(t.Context())
	if err != nil || len(groups) != 1 || groups[0].Key() != "truenas/vm/100" ||
		groups[0].Guest != "web" ||
		!groups[0].HasLast {
		t.Fatalf("groups = %+v, err = %v", groups, err)
	}
	if *seen != "PBSAPIToken="+tokenValue {
		t.Fatal("authorization header was not the PBS token")
	}
	if strings.Contains(logs.String(), "super-secret-value") ||
		strings.Contains(errText(err), "super-secret-value") {
		t.Fatalf("token was logged: %s", logs.String())
	}
}

func TestNullPBSInventory(t *testing.T) {
	for _, tc := range []struct {
		name   string
		stores string
	}{
		{name: "datastores", stores: `{"data":null}`},
		{name: "groups", stores: `{"data":[{"store":"test"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, leaf, fingerprint := testCert(t)
			srv := serve(t, leaf, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api2/json/admin/datastore":
					_, _ = ioWrite(w, tc.stores)
				case "/api2/json/admin/datastore/test/groups":
					_, _ = ioWrite(w, `{"data":null}`)
				default:
					http.NotFound(w, r)
				}
			})
			cfg := config.PBS{
				URL:         srv.URL,
				TokenFile:   tokenFile(t, tokenValue),
				Fingerprint: fingerprint,
			}
			api, err := NewAPI(cfg)
			if err != nil {
				t.Fatal(err)
			}
			collections, err := New(cfg, api, false).Collect(t.Context(), time.Now)
			if code := runner.Code(err); code != "decode" || len(collections) != 0 {
				t.Fatalf(
					"expected decode and no collections, got code %q and %+v",
					code,
					collections,
				)
			}
		})
	}
}

func TestRejectedResponsesDoNotEchoTheToken(t *testing.T) {
	_, leaf, fingerprint := testCert(t)
	logs := captureLogs(t)
	evil := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("redirect was followed")
	}))
	t.Cleanup(evil.Close)
	srv := serve(t, leaf, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", evil.URL)
		w.WriteHeader(http.StatusFound)
		_, _ = ioWrite(w, r.Header.Get("Authorization"))
	})
	api, err := NewAPI(
		config.PBS{URL: srv.URL, TokenFile: tokenFile(t, tokenValue), Fingerprint: fingerprint},
	)
	if err != nil {
		t.Fatal(err)
	}
	_, err = api.Groups(t.Context())
	if err == nil || runner.Code(err) != "http" ||
		strings.Contains(err.Error(), "super-secret-value") ||
		strings.Contains(logs.String(), "super-secret-value") {
		t.Fatalf("error = %v, logs = %s", err, logs.String())
	}
	plain := tokenFile(t, "hunter2")
	api, err = NewAPI(config.PBS{URL: srv.URL, TokenFile: plain, Fingerprint: fingerprint})
	if err != nil {
		t.Fatal(err)
	}
	_, err = api.Groups(t.Context())
	if err == nil || runner.Code(err) != "token_invalid" ||
		strings.Contains(err.Error(), "hunter2") {
		t.Fatalf("invalid token error = %v", err)
	}
}

func TestFingerprintAndCARejectTheWrongPeer(t *testing.T) {
	_, leaf, fingerprint := testCert(t)
	srv := serve(t, leaf, func(w http.ResponseWriter, r *http.Request) {
		_, _ = ioWrite(w, `{"data":[]}`)
	})
	api, err := NewAPI(
		config.PBS{
			URL:         srv.URL,
			TokenFile:   tokenFile(t, tokenValue),
			Fingerprint: strings.Repeat("ab", 32),
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = api.Groups(
		t.Context(),
	); err == nil || runner.Code(err) != "tls" ||
		strings.Contains(err.Error(), "super-secret-value") {
		t.Fatalf("wrong fingerprint = %v", err)
	}
	api, err = NewAPI(
		config.PBS{URL: srv.URL, TokenFile: tokenFile(t, tokenValue), Fingerprint: fingerprint},
	)
	if err != nil {
		t.Fatal(err)
	}
	groups, err := api.Groups(t.Context())
	if err != nil || len(groups) != 0 {
		t.Fatalf("pinned fingerprint = %+v, %v", groups, err)
	}
}

func ioWrite(w http.ResponseWriter, body string) (int, error) {
	return w.Write([]byte(body)) //nolint:gosec // Test handler serving fixture data.
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// snapshotsFixture follows PBS 4.2: a verified snapshot, a failed one, a
// never-verified one, and an ok one whose UPID has no readable start time.
const snapshotsFixture = `{"data":[
{"backup-type":"vm","backup-id":"100","backup-time":1700000000,"comment":"web","files":[{"filename":"index.json.blob","size":1}],"owner":"argus@pbs!token","protected":false,"size":17180001513,
 "verification":{"state":"ok","upid":"UPID:pbs:00000274:00000185:00000023:6B0519D0:verificationjob:truenas\\x3av\\x2d7c39db1e\\x2d61b9:root@pam:"}},
{"backup-type":"vm","backup-id":"100","backup-time":1699900000,"verification":{"state":"failed","upid":"UPID:pbs:1:2:3:6B0519D0:verify:x:root@pam:"}},
{"backup-type":"vm","backup-id":"100","backup-time":1699800000},
{"backup-type":"vm","backup-id":"100","backup-time":1699700000,"verification":{"state":"ok","upid":"not a upid"}},
{"backup-type":"vm","backup-id":"100","backup-time":1699600000,"verification":{"state":"bogus","upid":"UPID:pbs:1:2:3:6B0519D0:verify:x:root@pam:"}}
]}`

// verifyFixture lists an OK job, a job that never ran and a failed one whose
// state text must never be echoed.
const verifyFixture = `{"data":[
{"id":"v-7c39db1e-61b9","ignore-verified":true,"last-run-endtime":1797829200,"last-run-state":"OK","last-run-upid":"UPID:pbs:1:2:3:6B0519D0:verificationjob:x:root@pam:","next-run":1797915600,"ns":"","outdated-after":30,"schedule":"08:00","store":"truenas"},
{"id":"v-new","schedule":"daily","store":"truenas","ns":"vms"},
{"id":"v-bad","last-run-endtime":1797829200,"last-run-state":"verification failed super-secret-value","store":"truenas"},
{"id":"v-odd","last-run-state":"OK","last-run-endtime":1797829200,"store":"bad store/../x"}
]}`

// fixtureAPI returns a client for servePBS and the captured authorization header.
func fixtureAPI(t *testing.T) (*API, *string) {
	t.Helper()
	_, leaf, fingerprint := testCert(t)
	srv, seen := servePBS(t, leaf)
	api, err := NewAPI(
		config.PBS{URL: srv.URL, TokenFile: tokenFile(t, tokenValue), Fingerprint: fingerprint},
	)
	if err != nil {
		t.Fatal(err)
	}
	return api, seen
}

func TestSnapshotsUseTheToken(t *testing.T) {
	logs := captureLogs(t)
	api, seen := fixtureAPI(t)
	snapshots, err := api.Snapshots(t.Context(), "truenas")
	if err != nil || len(snapshots) != 5 {
		t.Fatalf("snapshots = %+v, %v", snapshots, err)
	}
	if *seen != "PBSAPIToken="+tokenValue {
		t.Fatal("authorization header was not the PBS token")
	}
	want := []Verification{VerifyOK, VerifyFailed, Unverified, VerifyUnreadable, VerifyUnreadable}
	for i, snapshot := range snapshots {
		if snapshot.Key() != "truenas/vm/100" || snapshot.Verification != want[i] {
			t.Fatalf("snapshot %d = %+v", i, snapshot)
		}
	}
	if snapshots[0].VerifiedAt.Unix() != 0x6B0519D0 || snapshots[0].Time.Unix() != 1700000000 {
		t.Fatalf("verified snapshot = %+v", snapshots[0])
	}
	if strings.Contains(logs.String(), "super-secret-value") {
		t.Fatalf("token was logged: %s", logs.String())
	}
}

func TestVerifyJobsUseTheTokenAndNeverEchoState(t *testing.T) {
	logs := captureLogs(t)
	api, seen := fixtureAPI(t)
	jobs, err := api.VerifyJobs(t.Context())
	if err != nil || len(jobs) != 3 {
		t.Fatalf("jobs = %+v, %v", jobs, err)
	}
	if *seen != "PBSAPIToken="+tokenValue {
		t.Fatal("authorization header was not the PBS token")
	}
	want := []VerifyJob{
		{
			Store:  "truenas",
			HasRun: true,
			OK:     true,
			End:    time.Unix(1797829200, 0).UTC(),
			HasEnd: true,
		},
		{Store: "truenas"},
		{Store: "truenas", HasRun: true, End: time.Unix(1797829200, 0).UTC(), HasEnd: true},
	}
	if !slices.Equal(jobs, want) {
		t.Fatalf("jobs = %+v", jobs)
	}
	collections, err := New(verifyConfig(), api, false).Collect(
		t.Context(),
		func() time.Time { return time.Unix(1797829200, 0) },
	)
	if err != nil {
		t.Fatal(err)
	}
	c := collections[0]
	if got := item(t, c, "truenas/vm/100").Results["verification"]; got != "verify_failed(1)" {
		t.Fatalf("verification = %s", got)
	}
	if c.Results["verify_jobs"] != "verify_job_failed(truenas)" {
		t.Fatalf("verify_jobs = %s", c.Results["verify_jobs"])
	}
	text := fmt.Sprintf("%+v %+v", jobs, c)
	if strings.Contains(text, "super-secret-value") ||
		strings.Contains(text, "verification failed") ||
		strings.Contains(logs.String(), "super-secret-value") {
		t.Fatalf("API text or token leaked: %s %s", text, logs.String())
	}
}

func TestSnapshotsBodyLimit(t *testing.T) {
	_, leaf, fingerprint := testCert(t)
	entry := `{"backup-type":"vm","backup-id":"100","backup-time":1700000000,"comment":"` +
		strings.Repeat("x", 800) + `"}`
	body := func(n int) string {
		return `{"data":[` + strings.TrimSuffix(strings.Repeat(entry+",", n), ",") + `]}`
	}
	var size int
	srv := serve(t, leaf, func(w http.ResponseWriter, r *http.Request) {
		_, _ = ioWrite(w, body(size))
	})
	api, err := NewAPI(
		config.PBS{URL: srv.URL, TokenFile: tokenFile(t, tokenValue), Fingerprint: fingerprint},
	)
	if err != nil {
		t.Fatal(err)
	}
	// About 2 MiB: past the 1 MiB limit of the other calls.
	size = 2500
	if snapshots, err := api.Snapshots(
		t.Context(),
		"truenas",
	); err != nil ||
		len(snapshots) != size {
		t.Fatalf("2 MiB listing = %d, %v", len(snapshots), err)
	}
	size = maxSnapshots + 1
	if _, err := api.Snapshots(t.Context(), "truenas"); runner.Code(err) != "decode" {
		t.Fatalf("over 16 MiB = %v", err)
	}
	if _, err := api.Snapshots(t.Context(), "../x"); runner.Code(err) != "invalid_group" {
		t.Fatalf("invalid store = %v", err)
	}
}

func TestSnapshotAndJobFailuresDoNotEchoTheToken(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		code int
		want string
	}{
		{name: "status", code: http.StatusInternalServerError, want: "http"},
		{name: "forbidden", code: http.StatusForbidden, want: "forbidden"},
		{name: "null", code: http.StatusOK, body: `{"data":null}`, want: "decode"},
		{
			name: "invalid id", code: http.StatusOK, want: "invalid_group",
			body: `{"data":[{"backup-type":"vm","backup-id":"a b","backup-time":1}]}`,
		},
		{
			name: "no time", code: http.StatusOK, want: "decode",
			body: `{"data":[{"backup-type":"vm","backup-id":"100"}]}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, leaf, fingerprint := testCert(t)
			logs := captureLogs(t)
			srv := serve(t, leaf, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.code)
				body := tc.body
				if body == "" {
					body = r.Header.Get("Authorization")
				}
				_, _ = ioWrite(w, body)
			})
			api, err := NewAPI(
				config.PBS{
					URL:         srv.URL,
					TokenFile:   tokenFile(t, tokenValue),
					Fingerprint: fingerprint,
				},
			)
			if err != nil {
				t.Fatal(err)
			}
			_, err = api.Snapshots(t.Context(), "truenas")
			if runner.Code(err) != tc.want || strings.Contains(errText(err), "super-secret-value") {
				t.Fatalf("snapshots error = %v", err)
			}
			if tc.name != "invalid id" && tc.name != "no time" {
				_, err = api.VerifyJobs(t.Context())
				if runner.Code(err) != tc.want ||
					strings.Contains(errText(err), "super-secret-value") {
					t.Fatalf("verify jobs error = %v", err)
				}
			}
			if strings.Contains(logs.String(), "super-secret-value") {
				t.Fatalf("token was logged: %s", logs.String())
			}
		})
	}
}
