package probe

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"syscall"
	"time"

	"github.com/zekihan/argus/internal/result"
)

const (
	refusalReadWait = 2 * time.Second
	inconclusive    = "inconclusive"
	notRefused      = "not_refused"
)

type refusalEvidence struct {
	verified  bool
	requested bool
	version   uint16
}

func (p *httpProbe) refusal(ctx context.Context, attempt Attempt, values map[string]string) {
	conn, err := openTarget(ctx, attempt, p.target, values)
	if err != nil {
		if values[dimConnect] == result.NA {
			values[dimConnect] = values[dimResolve]
		}
		return
	}
	defer func() { _ = conn.Close() }()
	opts := p.config.TLSOptions
	if opts.ServerName == "" {
		opts.ServerName = p.url.Hostname()
	}
	trust, err := tlsTrust(opts, nil, false)
	if err != nil {
		values[dimTLS] = "ca_unavailable"
		return
	}
	stop, err := bindConn(ctx, conn)
	if err != nil {
		values[dimTLS] = handshakeFailed
		return
	}
	defer stop()

	var evidence refusalEvidence
	var expiry time.Time
	trust.VerifyConnection = func(state tls.ConnectionState) error {
		evidence.verified = len(state.VerifiedChains) != 0
		if evidence.verified {
			expiry = state.PeerCertificates[0].NotAfter
		}
		return nil
	}
	trust.GetClientCertificate = func(request *tls.CertificateRequestInfo) (*tls.Certificate, error) {
		evidence.requested, evidence.version = true, request.Version
		return &tls.Certificate{}, nil
	}
	client := tls.Client(conn, trust)
	start := attempt.now()
	err = client.HandshakeContext(ctx)
	attempt.recordPhase(phaseTLS, start)
	if err != nil {
		values[dimTLS] = evidence.finish(ctx, err, tls.VersionTLS12)
		if _, invalid := errors.AsType[*tls.CertificateVerificationError](err); invalid {
			values[dimCertificate] = "invalid_certificate"
		}
	} else if !evidence.requested {
		values[dimTLS] = "no_certificate_request"
	} else {
		start := attempt.now()
		values[dimTLS] = p.readRefusal(ctx, client, evidence)
		attempt.recordPhase(phaseResponse, start)
	}
	if !expiry.IsZero() {
		certificate(expiry, attempt, opts.CertMinDays, values)
	}
	if values[dimTLS] == result.OK {
		latency(attempt, p.config.MaxLatencyMs, values)
	}
}

func (e refusalEvidence) finish(ctx context.Context, err error, phase uint16) string {
	if e.verified && e.requested && e.version == phase && isRefusalAlert(err, phase) {
		return result.OK
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) {
		return inconclusive
	}
	return failureCode(ctx, err, handshakeFailed)
}

func isRefusalAlert(err error, phase uint16) bool {
	remote, ok := errors.AsType[*net.OpError](err)
	if !ok || remote.Op != "remote error" {
		return false
	}
	alert := remote.Err.Error()
	switch phase {
	case tls.VersionTLS12:
		return alert == "tls: handshake failure" || alert == "tls: bad certificate"
	case tls.VersionTLS13:
		return alert == "tls: certificate required"
	default:
		return false
	}
}

func (p *httpProbe) readRefusal(
	ctx context.Context, client *tls.Conn, evidence refusalEvidence,
) string {
	deadline, hasDeadline := ctx.Deadline()
	readUntil := time.Now().Add(refusalReadWait)
	if hasDeadline && deadline.Before(readUntil) {
		readUntil = deadline
	}
	if err := client.SetReadDeadline(readUntil); err != nil {
		return handshakeFailed
	}
	reader := bufio.NewReader(io.LimitReader(client, maxBody))
	_, err := reader.Peek(1)
	if err != nil && !refusalReadTimedOut(err) {
		return evidence.finish(ctx, err, tls.VersionTLS13)
	}
	if ctx.Err() != nil || hasDeadline && !time.Now().Before(deadline) {
		return failureCode(ctx, context.DeadlineExceeded, handshakeFailed)
	}
	if deadlineErr := client.SetReadDeadline(deadline); deadlineErr != nil {
		return handshakeFailed
	}

	req, reqErr := http.NewRequestWithContext(ctx, p.config.Method, p.url.String(),
		strings.NewReader(p.config.RequestBody))
	if reqErr != nil {
		return handshakeFailed
	}
	req.Header, req.Close = p.config.Headers.Clone(), true
	setUserAgent(req, p.config.UserAgent)
	if err != nil {
		if writeErr := req.Write(client); writeErr != nil {
			return evidence.finish(ctx, writeErr, 0)
		}
	}
	resp, err := http.ReadResponse(reader, req)
	if err != nil {
		return evidence.finish(ctx, err, 0)
	}
	// Close the socket before the response body, which may try to drain it.
	_ = client.Close()
	_ = resp.Body.Close()
	return notRefused
}

func refusalReadTimedOut(err error) bool {
	timeout, ok := errors.AsType[net.Error](err)
	return ok && timeout.Timeout()
}
