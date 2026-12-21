package truenas

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1" //nolint:gosec // RFC 6455 defines Sec-WebSocket-Accept with SHA-1.
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/zekihan/argus/internal/runner"
)

// WebSocket opcodes (RFC 6455 section 5.2).
const (
	opContinuation = 0x0
	opText         = 0x1
	opBinary       = 0x2
	opClose        = 0x8
	opPing         = 0x9
	opPong         = 0xA
)

const (
	acceptGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	// A reassembled server message may not exceed maxMessage bytes.
	maxMessage = 8 << 20
	// The RFC limits a control frame payload to maxControl bytes.
	maxControl = 125
)

// wsConn is a minimal client side of RFC 6455: text messages only, every
// frame masked, no extensions.
type wsConn struct {
	conn net.Conn
	br   *bufio.Reader
	stop func() bool
}

// dialWebSocket opens a TLS connection to the origin and upgrades path. The
// connection closes when ctx ends; its deadline bounds every read and write.
func dialWebSocket(
	ctx context.Context,
	origin *url.URL,
	path, host string,
	tlsConfig *tls.Config,
) (*wsConn, error) {
	addr := origin.Host
	if origin.Port() == "" {
		addr = net.JoinHostPort(origin.Hostname(), "443")
	}
	dialer := tls.Dialer{NetDialer: &net.Dialer{}, Config: tlsConfig}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, transportError(ctx, err)
	}
	ws := &wsConn{conn: conn, br: bufio.NewReaderSize(conn, 64<<10)}
	ws.stop = context.AfterFunc(ctx, func() { _ = conn.Close() })
	if deadline, ok := ctx.Deadline(); ok {
		if err := conn.SetDeadline(deadline); err != nil {
			ws.close()
			return nil, transportError(ctx, err)
		}
	}
	if err := ws.handshake(ctx, origin, path, host); err != nil {
		ws.close()
		return nil, err
	}
	return ws, nil
}

func (w *wsConn) handshake(ctx context.Context, origin *url.URL, path, host string) error {
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return runner.Fail("request_failed")
	}
	key := base64.StdEncoding.EncodeToString(nonce)
	target := url.URL{Scheme: "https", Host: origin.Host, Path: path}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return runner.Fail("request_failed")
	}
	req.Host = host
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Sec-WebSocket-Key", key)
	req.Header.Set("Sec-WebSocket-Version", "13")
	if err := req.Write(w.conn); err != nil {
		return transportError(ctx, err)
	}
	resp, err := http.ReadResponse(w.br, req)
	if err != nil {
		return transportError(ctx, err)
	}
	_ = resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusSwitchingProtocols:
	case http.StatusUnauthorized:
		return runner.Fail("unauthorized")
	case http.StatusForbidden:
		return runner.Fail("forbidden")
	default:
		return runner.Fail("http")
	}
	sum := sha1.Sum([]byte(key + acceptGUID)) //nolint:gosec // RFC 6455 accept hash.
	if !strings.EqualFold(resp.Header.Get("Upgrade"), "websocket") ||
		!headerHasToken(resp.Header, "Connection", "upgrade") ||
		resp.Header.Get("Sec-WebSocket-Accept") != base64.StdEncoding.EncodeToString(sum[:]) ||
		resp.Header.Get("Sec-WebSocket-Extensions") != "" {
		return runner.Fail("protocol")
	}
	return nil
}

func headerHasToken(h http.Header, name, token string) bool {
	for _, value := range h.Values(name) {
		for part := range strings.SplitSeq(value, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return true
			}
		}
	}
	return false
}

// writeFrame sends one final, masked frame.
func (w *wsConn) writeFrame(ctx context.Context, opcode byte, payload []byte) error {
	header := make([]byte, 0, 14)
	header = append(header, 0x80|opcode)
	switch n := len(payload); {
	case n <= maxControl:
		header = append(header, 0x80|byte(n))
	case n <= 0xFFFF:
		header = append(header, 0x80|126)
		header = binary.BigEndian.AppendUint16(header, uint16(n))
	default:
		header = append(header, 0x80|127)
		header = binary.BigEndian.AppendUint64(header, uint64(n))
	}
	mask := make([]byte, 4)
	if _, err := rand.Read(mask); err != nil {
		return runner.Fail("request_failed")
	}
	header = append(header, mask...)
	frame := make([]byte, len(header)+len(payload))
	copy(frame, header)
	for i, b := range payload {
		frame[len(header)+i] = b ^ mask[i%4]
	}
	if _, err := w.conn.Write(frame); err != nil {
		return transportError(ctx, err)
	}
	return nil
}

// readMessage returns the next complete text message, answering pings.
func (w *wsConn) readMessage(ctx context.Context) ([]byte, error) {
	var message []byte
	started := false
	for {
		fin, opcode, payload, err := w.readFrame(ctx, maxMessage-len(message))
		if err != nil {
			return nil, err
		}
		switch opcode {
		case opPing:
			if err := w.writeFrame(ctx, opPong, payload); err != nil {
				return nil, err
			}
			continue
		case opPong:
			continue
		case opClose:
			return nil, runner.Fail("closed")
		case opBinary:
			return nil, runner.Fail("protocol")
		case opText:
			if started {
				return nil, runner.Fail("protocol")
			}
			started = true
		case opContinuation:
			if !started {
				return nil, runner.Fail("protocol")
			}
		default:
			return nil, runner.Fail("protocol")
		}
		message = append(message, payload...)
		if fin {
			return message, nil
		}
	}
}

// readFrame reads one frame whose payload must not exceed budget bytes.
func (w *wsConn) readFrame(ctx context.Context, budget int) (bool, byte, []byte, error) {
	var head [2]byte
	if _, err := io.ReadFull(w.br, head[:]); err != nil {
		return false, 0, nil, transportError(ctx, err)
	}
	fin := head[0]&0x80 != 0
	opcode := head[0] & 0x0F
	// No extension was negotiated, so the reserved bits must be clear, and a
	// server never masks its frames.
	if head[0]&0x70 != 0 || head[1]&0x80 != 0 {
		return false, 0, nil, runner.Fail("protocol")
	}
	length := uint64(head[1] & 0x7F)
	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(w.br, ext[:]); err != nil {
			return false, 0, nil, transportError(ctx, err)
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(w.br, ext[:]); err != nil {
			return false, 0, nil, transportError(ctx, err)
		}
		length = binary.BigEndian.Uint64(ext[:])
	}
	control := opcode&0x8 != 0
	if control && (!fin || length > maxControl) {
		return false, 0, nil, runner.Fail("protocol")
	}
	if !control && length > uint64(max(budget, 0)) {
		return false, 0, nil, runner.Fail("too_large")
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(w.br, payload); err != nil {
		return false, 0, nil, transportError(ctx, err)
	}
	return fin, opcode, payload, nil
}

func (w *wsConn) close() {
	w.stop()
	_ = w.conn.Close()
}

// transportError maps a dial, TLS or I/O failure to a fixed code.
func transportError(ctx context.Context, err error) error {
	var verify *tls.CertificateVerificationError
	var hostname x509.HostnameError
	var authority x509.UnknownAuthorityError
	var invalid x509.CertificateInvalidError
	switch {
	case errors.Is(err, errTLS) || errors.As(err, &verify) || errors.As(err, &hostname) ||
		errors.As(err, &authority) || errors.As(err, &invalid):
		return runner.Fail("tls")
	case ctx.Err() != nil || errors.Is(err, os.ErrDeadlineExceeded):
		return runner.Fail("timeout")
	default:
		return runner.Fail("request_failed")
	}
}
