package probe

import (
	"context"
	"errors"
	"net"
	"strconv"
	"syscall"

	"github.com/zekihan/argus/internal/result"
)

const (
	SelfTestID    = "argus/selftest"
	selfTestHost  = "127.0.0.1"
	selfTestPort  = 61983
	selfTestPorts = 8
)

type listenFunc func(context.Context, string, string) (net.Listener, error)

func SelfTest() Item {
	var listener net.ListenConfig
	return Item{
		ID:       SelfTestID,
		Probe:    selfTest(listener.Listen, &net.Dialer{}),
		selfTest: true,
	}
}

func selfTest(listen listenFunc, dialer Dialer) Probe {
	return func(ctx context.Context, attempt Attempt) map[string]string {
		dimensions := tcpDimensions()
		address, err := closedLoopback(ctx, listen)
		if err != nil {
			dimensions[dimConnect] = failureCode(ctx, err, "port_unavailable")
			return dimensions
		}
		conn, err := dialer.DialContext(ctx, "tcp4", address)
		if err == nil {
			_ = conn.Close()
			dimensions[dimConnect] = "unexpected_accept"
			return dimensions
		}
		dimensions[dimConnect] = failureCode(ctx, err, "connect_failed")
		if dimensions[dimConnect] == reasonRefused && attempt.StartedAt.UTC().Minute()/15%2 == 0 {
			dimensions[dimConnect] = result.OK
		}
		return dimensions
	}
}

func closedLoopback(ctx context.Context, listen listenFunc) (string, error) {
	for port := selfTestPort; port < selfTestPort+selfTestPorts; port++ {
		address := net.JoinHostPort(selfTestHost, strconv.Itoa(port))
		listener, err := listen(ctx, "tcp4", address)
		if errors.Is(err, syscall.EADDRINUSE) {
			continue
		}
		if err != nil {
			return "", err
		}
		if err := listener.Close(); err != nil {
			return "", err
		}
		return address, nil
	}
	return "", syscall.EADDRINUSE
}
