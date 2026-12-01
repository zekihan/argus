package probe

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/zekihan/argus/internal/result"
)

const (
	dimResolve = "resolve"
	dimConnect = "connect"
	dimReply   = "reply"
	dimLatency = "latency"

	reasonRefused = "refused"
	maxReply      = 4 << 10
)

// Resolver follows net.Resolver's ip, ip4 and ip6 lookup contract.
type Resolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

type Dialer interface {
	DialContext(ctx context.Context, network, address string) (net.Conn, error)
}

type TCPConfig struct {
	Address        string // host:port
	IPFamily       string // any, 4 or 6
	ConnectTo      string
	Send           string
	ExpectPrefix   string
	ExpectContains string
	MaxLatencyMs   int
}

type tcpProbe struct {
	config  TCPConfig
	host    string
	port    string
	family  string
	literal netip.Addr

	resolver Resolver
	dialer   Dialer
}

// NewTCP builds a TCP probe. A nil resolver uses the system resolver and a nil
// dialer opens real TCP connections.
//
// Resolve reports resolve_failed for lookup errors and no_addresses when the
// lookup yields no IPs in the requested family. Connect uses connect_failed
// for other dial errors. Reply uses send_failed for other write errors,
// reply_failed for other read or deadline errors, prefix_mismatch for a
// different or incomplete prefix, and contains_mismatch for a missing
// substring. Across these stages, recognized network
// errors use refused, timeout, unreachable or reset. Latency uses
// latency_exceeded when the successful exchange took longer than its limit.
func NewTCP(config TCPConfig, resolver Resolver, dialer Dialer) (Probe, error) {
	p, err := newTCPProbe(config)
	if err != nil {
		return nil, err
	}
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	if dialer == nil {
		dialer = &net.Dialer{}
	}
	p.resolver = resolver
	p.dialer = dialer
	return p.run, nil
}

func newTCPProbe(config TCPConfig) (*tcpProbe, error) {
	host, port, err := net.SplitHostPort(config.Address)
	portNumber, portErr := strconv.ParseUint(port, 10, 16)
	if err != nil || portErr != nil || portNumber == 0 || host == "" {
		return nil, errors.New("invalid tcp address")
	}
	family := "ip"
	switch config.IPFamily {
	case "", "any":
	case "4", "6":
		family += config.IPFamily
	default:
		return nil, errors.New("invalid tcp ip family")
	}
	if err := validateTCPReply(config.ExpectPrefix, config.ExpectContains); err != nil {
		return nil, err
	}
	if !validLatencyLimit(config.MaxLatencyMs) {
		return nil, errors.New("invalid tcp latency limit")
	}
	p := &tcpProbe{config: config, host: host, port: port, family: family}
	if config.ConnectTo != "" {
		p.literal, err = netip.ParseAddr(config.ConnectTo)
		if err != nil {
			return nil, errors.New("invalid tcp connectTo address")
		}
	} else if addr, err := netip.ParseAddr(host); err == nil {
		p.literal = addr
	}
	if p.literal.IsValid() && !p.matches(p.literal) {
		return nil, errors.New("tcp address does not match ip family")
	}
	return p, nil
}

func validateTCPReply(prefix, contains string) error {
	if len(prefix) > maxReply {
		return errors.New("tcp prefix exceeds 4096 bytes")
	}
	if len(contains) > maxReply {
		return errors.New("tcp substring exceeds 4096 bytes")
	}
	if prefix != "" && contains != "" {
		return errors.New("tcp expectPrefix and expectContains are mutually exclusive")
	}
	return nil
}

func validLatencyLimit(ms int) bool {
	const maxDuration = time.Duration(1<<63 - 1)
	return ms >= 0 && int64(ms) <= int64(maxDuration/time.Millisecond)
}

func tcpDimensions() map[string]string {
	return map[string]string{
		dimResolve: result.NA,
		dimConnect: result.NA,
		dimReply:   result.NA,
		dimLatency: result.NA,
	}
}

func (p *tcpProbe) matches(ip netip.Addr) bool {
	ip = ip.Unmap()
	return ip.IsValid() && (p.family == "ip" || ip.Is4() == (p.family == "ip4"))
}

func (p *tcpProbe) resolve(ctx context.Context, dimensions map[string]string) []netip.Addr {
	if p.literal.IsValid() {
		return []netip.Addr{p.literal.Unmap()}
	}
	addresses, err := p.resolver.LookupNetIP(ctx, p.family, p.host)
	if err != nil || ctx.Err() != nil {
		dimensions[dimResolve] = failureCode(ctx, err, "resolve_failed")
		return nil
	}
	matches := make([]netip.Addr, 0, len(addresses))
	for _, ip := range addresses {
		if p.matches(ip) {
			matches = append(matches, ip.Unmap())
		}
	}
	dimensions[dimResolve] = result.OK
	if len(matches) == 0 {
		dimensions[dimResolve] = "no_addresses"
	}
	return matches
}

func (p *tcpProbe) run(ctx context.Context, attempt Attempt) map[string]string {
	dimensions := tcpDimensions()
	addresses := p.resolve(ctx, dimensions)
	if len(addresses) == 0 {
		return dimensions
	}

	conn, err := p.connect(ctx, attempt, addresses)
	if err != nil {
		dimensions[dimConnect] = failureCode(ctx, err, "connect_failed")
		return dimensions
	}
	defer func() { _ = conn.Close() }()
	dimensions[dimConnect] = result.OK
	if p.config.Send != "" || p.config.ExpectPrefix != "" || p.config.ExpectContains != "" {
		dimensions[dimReply] = p.reply(ctx, conn)
		if !result.Healthy(dimensions[dimReply]) {
			return dimensions
		}
	}
	if p.config.MaxLatencyMs > 0 {
		dimensions[dimLatency] = result.OK
		if attempt.Elapsed() > time.Duration(p.config.MaxLatencyMs)*time.Millisecond {
			dimensions[dimLatency] = "latency_exceeded"
		}
	}
	return dimensions
}

// Each address gets a share of the remaining deadline so a blackholed address
// leaves a chance for fallback, including to the other IP family.
func (p *tcpProbe) connect(
	ctx context.Context, attempt Attempt, addresses []netip.Addr,
) (net.Conn, error) {
	var firstErr error
	for i, ip := range addresses {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		conn, err := p.dial(ctx, attempt, ip, len(addresses)-i)
		if err == nil {
			if err := ctx.Err(); err != nil {
				_ = conn.Close()
				return nil, err
			}
			return conn, nil
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	return nil, firstErr
}

func (p *tcpProbe) dial(
	ctx context.Context, attempt Attempt, ip netip.Addr, remaining int,
) (net.Conn, error) {
	if deadline, ok := ctx.Deadline(); ok && remaining > 1 {
		budget := deadline.Sub(attempt.now()) / time.Duration(remaining)
		child, cancel := attempt.withTimeout(ctx, budget)
		defer cancel()
		ctx = child
	}
	network := "tcp6"
	if ip.Is4() {
		network = "tcp4"
	}
	return p.dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), p.port))
}

func (p *tcpProbe) reply(ctx context.Context, conn net.Conn) string {
	if deadline, ok := ctx.Deadline(); ok {
		if err := conn.SetDeadline(deadline); err != nil {
			return failureCode(ctx, err, "reply_failed")
		}
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	if p.config.Send != "" {
		n, err := io.WriteString(conn, p.config.Send)
		if err != nil || n != len(p.config.Send) {
			return failureCode(ctx, err, "send_failed")
		}
	}
	if p.config.ExpectContains != "" {
		return readContains(ctx, conn, []byte(p.config.ExpectContains))
	}
	if p.config.ExpectPrefix == "" {
		return result.OK
	}
	return readPrefix(ctx, conn, p.config.ExpectPrefix)
}

func readPrefix(ctx context.Context, conn net.Conn, prefix string) string {
	var buf [maxReply]byte
	for prefix != "" {
		n, err := conn.Read(buf[:len(prefix)])
		if !strings.HasPrefix(prefix, string(buf[:n])) {
			return "prefix_mismatch"
		}
		prefix = prefix[n:]
		if prefix == "" {
			break
		}
		if errors.Is(err, io.EOF) {
			return "prefix_mismatch"
		}
		if err != nil {
			return failureCode(ctx, err, "reply_failed")
		}
	}
	return result.OK
}

func readContains(ctx context.Context, conn net.Conn, needle []byte) string {
	var buf [maxReply]byte
	for end := 0; end < len(buf); {
		start := max(0, end-len(needle)+1)
		n, err := conn.Read(buf[end:])
		end += n
		if bytes.Contains(buf[start:end], needle) {
			return result.OK
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return failureCode(ctx, err, "reply_failed")
		}
	}
	return "contains_mismatch"
}

func failureCode(ctx context.Context, err error, fallback string) string {
	var timeout interface{ Timeout() bool }
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded),
		errors.Is(err, context.DeadlineExceeded),
		errors.Is(err, syscall.ETIMEDOUT),
		errors.As(err, &timeout) && timeout.Timeout():
		return reasonTimeout
	case errors.Is(err, syscall.ECONNREFUSED):
		return reasonRefused
	case errors.Is(err, syscall.ECONNRESET), errors.Is(err, syscall.EPIPE):
		return "reset"
	case errors.Is(err, syscall.ENETUNREACH), errors.Is(err, syscall.EHOSTUNREACH):
		return "unreachable"
	default:
		return fallback
	}
}
