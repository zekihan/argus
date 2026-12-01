package probe

import (
	"context"
	"net"
	"net/netip"
	"time"

	"github.com/zekihan/argus/internal/result"
)

const (
	dimTLS         = "tls"
	dimCertificate = "certificate"
	codeConnect    = "connect_failed"
	codeInvalid    = "invalid_response"
)

func dimensions(names ...string) map[string]string {
	values := make(map[string]string, len(names))
	for _, name := range names {
		values[name] = result.NA
	}
	return values
}

func networkTarget(
	address, family, connectTo string,
	resolver Resolver,
	dialer Dialer,
) (*tcpProbe, error) {
	target, err := newTCPProbe(TCPConfig{Address: address, IPFamily: family, ConnectTo: connectTo})
	if err != nil {
		return nil, err
	}
	if dialer == nil {
		dialer = &net.Dialer{}
	}
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	target.resolver, target.dialer = resolver, dialer
	return target, nil
}

func openTarget(
	ctx context.Context, attempt Attempt, target *tcpProbe, values map[string]string,
) (net.Conn, error) {
	addresses := target.resolve(ctx, values)
	if len(addresses) == 0 {
		return nil, errNoAddresses
	}
	conn, err := target.connect(ctx, attempt, addresses)
	values[dimConnect] = result.OK
	if err != nil {
		values[dimConnect] = failureCode(ctx, err, codeConnect)
	}
	return conn, err
}

func bindConn(ctx context.Context, conn net.Conn) (func(), error) {
	if deadline, ok := ctx.Deadline(); ok {
		if err := conn.SetDeadline(deadline); err != nil {
			return nil, err
		}
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	return func() { stop() }, nil
}

func latency(attempt Attempt, maxMs int, values map[string]string) {
	if maxMs > 0 {
		values[dimLatency] = result.OK
		if attempt.Elapsed() > time.Duration(maxMs)*time.Millisecond {
			values[dimLatency] = "latency_exceeded"
		}
	}
}

func literalHost(addr string) bool {
	ip, err := netip.ParseAddr(addr)
	return err == nil && ip.Zone() == ""
}
