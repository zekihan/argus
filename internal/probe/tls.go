package probe

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"os"
	"time"

	"github.com/zekihan/argus/internal/result"
)

const (
	handshakeFailed = "handshake_failed"
	day             = 24 * time.Hour
)

type TLSOptions struct {
	CAFile      string
	ServerName  string
	CertMinDays int
}

type TLSConfig struct {
	TLSOptions

	Address      string
	IPFamily     string
	ConnectTo    string
	MaxLatencyMs int
}

func NewTLS(config TLSConfig, resolver Resolver, dialer Dialer) (Probe, error) {
	target, err := networkTarget(
		config.Address,
		config.IPFamily,
		config.ConnectTo,
		resolver,
		dialer,
	)
	if err != nil {
		return nil, err
	}
	if !validDays(config.CertMinDays) || !validLatencyLimit(config.MaxLatencyMs) {
		return nil, errors.New("invalid TLS threshold")
	}
	opts := config.TLSOptions
	if opts.ServerName == "" {
		opts.ServerName = target.host
	}
	return func(ctx context.Context, attempt Attempt) map[string]string {
		values := dimensions(dimResolve, dimConnect, dimTLS, dimCertificate, dimLatency)
		conn, err := openTarget(ctx, attempt, target, values)
		if err != nil {
			return values
		}
		defer func() { _ = conn.Close() }()
		trust, err := tlsTrust(opts, nil, false)
		if err != nil {
			values[dimTLS] = "ca_unavailable"
			return values
		}
		if _, err := handshake(ctx, conn, trust, attempt, opts.CertMinDays, values); err == nil {
			latency(attempt, config.MaxLatencyMs, values)
		}
		return values
	}, nil
}

func validDays(days int) bool {
	return days >= 0 && int64(days) <= int64((1<<63-1)/day)
}

func tlsTrust(opts TLSOptions, identity *tls.Certificate, private bool) (*tls.Config, error) {
	roots, err := probeRoots(opts.CAFile, private)
	if err != nil {
		return nil, err
	}
	config := &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots, ServerName: opts.ServerName}
	if identity != nil {
		config.Certificates = []tls.Certificate{*identity}
	}
	return config, nil
}

func probeRoots(path string, private bool) (*x509.CertPool, error) {
	if path == "" && !private {
		return nil, nil //nolint:nilnil // Nil roots select the system pool in tls.Config.
	}
	roots := x509.NewCertPool()
	if !private {
		var err error
		roots, err = x509.SystemCertPool()
		if err != nil {
			return nil, err
		}
	}
	bundle, err := os.ReadFile(path)
	if err != nil || !roots.AppendCertsFromPEM(bundle) {
		return nil, errors.New("invalid CA bundle")
	}
	return roots, nil
}

func handshake(
	ctx context.Context, conn net.Conn, config *tls.Config, attempt Attempt, days int,
	values map[string]string,
) (*tls.Conn, error) {
	client := tls.Client(conn, config)
	start := attempt.now()
	err := client.HandshakeContext(ctx)
	attempt.recordPhase(phaseTLS, start)
	if err != nil {
		fallback := handshakeFailed
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			fallback = "reset"
		}
		values[dimTLS] = failureCode(ctx, err, fallback)
		if _, invalid := errors.AsType[*tls.CertificateVerificationError](err); invalid {
			values[dimCertificate] = "invalid_certificate"
		}
		return nil, err
	}
	values[dimTLS] = result.OK
	certificate(client.ConnectionState().PeerCertificates[0].NotAfter, attempt, days, values)
	return client, nil
}

func certificate(expiry time.Time, attempt Attempt, days int, values map[string]string) {
	attempt.certificate(expiry)
	// Preserve an expiry failure from any preceding hop.
	if days == 0 || !result.Healthy(values[dimCertificate]) {
		return
	}
	remaining := expiry.Sub(attempt.now())
	if remaining < time.Duration(days)*day {
		values[dimCertificate] = result.Reason("expires_soon", result.Days(remaining.Hours()/24))
		return
	}
	values[dimCertificate] = result.OK
}
