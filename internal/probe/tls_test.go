package probe

import (
	"bufio"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/zekihan/argus/internal/result"
)

type probeDialFunc func(context.Context, string, string) (net.Conn, error)

func (f probeDialFunc) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return f(ctx, network, addr)
}

type writeObserver struct {
	net.Conn

	writes *atomic.Int32
}

func (conn writeObserver) Write(data []byte) (int, error) {
	conn.writes.Add(1)
	return conn.Conn.Write(data)
}

func TestTLSProbe(t *testing.T) {
	server, ca := tlsFixture(t, http.NotFoundHandler(), nil, false)
	for _, tc := range []struct {
		name              string
		options           TLSOptions
		tls, cert, timing string
	}{
		{"valid", TLSOptions{CAFile: ca, CertMinDays: 1}, result.OK, result.OK, "latency_exceeded"},
		{"expiry", TLSOptions{CAFile: ca, CertMinDays: 100000}, result.OK, "expires_soon", "latency_exceeded"},
		{"invalid-cert", TLSOptions{CAFile: ca, ServerName: "no-match.example"}, handshakeFailed, "invalid_certificate", result.NA},
		{"invalid-ca", TLSOptions{CAFile: filepath.Join(t.TempDir(), "missing")}, "ca_unavailable", result.NA, result.NA},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := NewTLS(TLSConfig{
				Address: server.Listener.Addr().String(), TLSOptions: tc.options, MaxLatencyMs: 1,
			}, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			got := p(t.Context(), Attempt{StartedAt: time.Now().Add(-time.Second)})
			if tc.cert == "expires_soon" {
				got[dimCertificate] = result.ReasonCode(got[dimCertificate])
			}
			expectDimensions(t, got, map[string]string{
				dimResolve: result.NA, dimConnect: result.OK, dimTLS: tc.tls,
				dimCertificate: tc.cert, dimLatency: tc.timing,
			})
		})
	}
}

func TestTLSHandshakeReset(t *testing.T) {
	for _, readErr := range []error{io.EOF, io.ErrUnexpectedEOF, syscall.ECONNRESET} {
		t.Run(readErr.Error(), func(t *testing.T) {
			dialer := probeDialFunc(func(context.Context, string, string) (net.Conn, error) {
				return &testConn{Reader: errIO{err: readErr}, Writer: io.Discard}, nil
			})
			check, err := NewTLS(TLSConfig{Address: "192.0.2.1:443"}, nil, dialer)
			if err != nil {
				t.Fatal(err)
			}
			attempt := Attempt{StartedAt: time.Now(), details: &Details{}}
			expectDimensions(t, check(t.Context(), attempt), map[string]string{
				dimConnect: result.OK, dimTLS: "reset",
			})
			timings := attempt.details.Timings
			if timings.ConnectMS == nil || timings.TLSMS == nil || timings.ResponseMS != nil {
				t.Fatalf("TLS reset timings: %+v", timings)
			}
		})
	}
}

func TestClientCertificateRefusal(t *testing.T) {
	for _, version := range []uint16{tls.VersionTLS12, tls.VersionTLS13} {
		t.Run(strconv.Itoa(int(version)), func(t *testing.T) {
			for _, tc := range []struct {
				name, reason string
				auth         tls.ClientAuthType
				version      uint16
			}{
				{"refused", result.OK, tls.RequireAnyClientCert, version},
				{"no-request", "no_certificate_request", tls.NoClientCert, version},
				{"accepted", notRefused, tls.RequestClientCert, version},
				{"invalid-server-certificate", handshakeFailed, tls.RequireAnyClientCert, version},
				{"version-mismatch", handshakeFailed, tls.RequireAnyClientCert, tls.VersionTLS11},
			} {
				t.Run(tc.name, func(t *testing.T) {
					t.Parallel()
					fixtureRefusal(t, tc.version, tc.auth, tc.name, tc.reason)
				})
			}
			t.Run("optional-certificate-connection-closed", func(t *testing.T) {
				t.Parallel()
				testOptionalCertClosed(t, version)
			})
			t.Run("tcp-refused", func(t *testing.T) {
				t.Parallel()
				listener := probeListener(t)
				addr := listener.Addr().String()
				if err := listener.Close(); err != nil {
					t.Fatal(err)
				}
				got := httpSample(t, HTTPConfig{URL: "https://" + addr, ClientCertRequired: true})
				expectDimensions(
					t,
					got,
					map[string]string{dimConnect: reasonRefused, dimTLS: result.NA},
				)
			})
		})
	}
}

func fixtureRefusal(t *testing.T, version uint16, auth tls.ClientAuthType, name, want string) {
	t.Helper()
	var writes, httpCalls atomic.Int32
	server, ca := tlsFixture(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		httpCalls.Add(1)
		w.WriteHeader(http.StatusOK)
	}), &tls.Config{MinVersion: version, MaxVersion: version, ClientAuth: auth}, false)
	watch := probeDialFunc(func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return writeObserver{Conn: conn, writes: &writes}, nil
	})
	cfg := HTTPConfig{URL: server.URL, CAFile: ca, ClientCertRequired: true, Control: "allowed"}
	if name == "invalid-server-certificate" {
		cfg.ServerName = "not-in-the-server-certificate.example"
	}
	p, err := NewHTTP(cfg, nil, watch)
	if err != nil {
		t.Fatal(err)
	}
	expectDimensions(t, executeProbe(t, p), map[string]string{
		dimConnect: result.OK, dimTLS: want, dimStatus: result.NA, dimAuth: result.NA,
	})
	if name == "refused" && (httpCalls.Load() != 0 || writes.Load() != 2) {
		t.Errorf(
			"refusal must arrive before any HTTP write, got %d TLS writes and %d HTTP requests",
			writes.Load(),
			httpCalls.Load(),
		)
	}
	if name == "accepted" && httpCalls.Load() != 1 {
		t.Errorf("expected request after read timeout, got %d", httpCalls.Load())
	}
}

func probeListener(t *testing.T) net.Listener {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), dnsTCP, "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	return listener
}

func testOptionalCertClosed(t *testing.T, version uint16) {
	t.Helper()
	server, ca := tlsFixture(t, http.NotFoundHandler(), nil, false)
	listener := probeListener(t)
	defer listener.Close()
	serverTLS := &tls.Config{
		MinVersion: version, MaxVersion: version,
		ClientAuth: tls.RequestClientCert, Certificates: server.TLS.Certificates,
	}
	done := make(chan struct{})
	ctx := t.Context()
	go func() {
		defer close(done)
		for range 2 {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			serveOptionalCert(ctx, conn, serverTLS)
		}
	}()
	t.Cleanup(func() { <-done })
	cfg := HTTPConfig{
		URL:                "https://" + listener.Addr().String(),
		CAFile:             ca,
		ClientCertRequired: true,
	}
	expectDimensions(t, httpSample(t, cfg), map[string]string{dimTLS: inconclusive})
	dir := t.TempDir()
	files := IdentityFiles{
		CertFile: filepath.Join(dir, "cert.pem"),
		KeyFile:  filepath.Join(dir, "key.pem"),
	}
	writeIdentity(t, files, "allowed")
	cfg.ClientCertRequired, cfg.Identity = false, &files
	expectDimensions(
		t,
		httpSample(t, cfg),
		map[string]string{dimTLS: result.OK, dimStatus: result.OK},
	)
}

func serveOptionalCert(ctx context.Context, conn net.Conn, cfg *tls.Config) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	server := tls.Server(conn, cfg)
	if err := server.HandshakeContext(ctx); err != nil ||
		len(server.ConnectionState().PeerCertificates) == 0 {
		return
	}
	req, err := http.ReadRequest(bufio.NewReader(server))
	if err != nil {
		return
	}
	_ = req.Body.Close()
	_, _ = io.WriteString(
		server,
		fmt.Sprintf(
			"HTTP/1.1 %d OK\r\nContent-Length: 0\r\nConnection: close\r\n\r\n",
			http.StatusOK,
		),
	)
}
