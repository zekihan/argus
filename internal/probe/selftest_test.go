package probe

import (
	"context"
	"errors"
	"net"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/zekihan/argus/internal/result"
)

func TestSelfTestPhases(t *testing.T) {
	item := SelfTest()
	if item.ID != SelfTestID || !item.selfTest || item.Gate {
		t.Fatalf("unexpected self-test registration %+v", item)
	}
	start := time.Date(2026, time.December, 1, 0, 0, 0, 0, time.UTC)
	for _, tt := range []struct {
		elapsed time.Duration
		want    string
	}{
		{elapsed: -time.Nanosecond, want: reasonRefused},
		{elapsed: 0, want: result.OK},
		{elapsed: 15*time.Minute - time.Nanosecond, want: result.OK},
		{elapsed: 15 * time.Minute, want: reasonRefused},
		{elapsed: 30*time.Minute - time.Nanosecond, want: reasonRefused},
		{elapsed: 30 * time.Minute, want: result.OK},
		{elapsed: 45 * time.Minute, want: reasonRefused},
		{elapsed: time.Hour, want: result.OK},
	} {
		loc := time.FixedZone("local", 17*60)
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		attempt := Attempt{StartedAt: start.Add(tt.elapsed).In(loc)}
		got := item.Probe(ctx, attempt)
		cancel()
		if got[dimConnect] != tt.want || got[dimResolve] != result.NA ||
			got[dimReply] != result.NA || got[dimLatency] != result.NA {
			t.Errorf("phase at %v: got %v, want %v on connect", tt.elapsed, got, tt.want)
		}
	}
}

type selfTestListener struct {
	net.Listener

	closed bool
}

func (l *selfTestListener) Close() error {
	l.closed = true
	return nil
}

func TestSelfTestSkipsOccupiedPort(t *testing.T) {
	wantFirst := net.JoinHostPort(selfTestHost, strconv.Itoa(selfTestPort))
	wantSecond := net.JoinHostPort(selfTestHost, strconv.Itoa(selfTestPort+1))
	listener := &selfTestListener{}
	var attempts int
	listen := func(_ context.Context, network, address string) (net.Listener, error) {
		attempts++
		switch {
		case network == "tcp4" && address == wantFirst && attempts == 1:
			return nil, syscall.EADDRINUSE
		case network == "tcp4" && address == wantSecond && attempts == 2:
			return listener, nil
		default:
			t.Errorf("unexpected bind %s %s", network, address)
			return nil, errors.New("unexpected bind")
		}
	}
	conn := &testConn{}
	dialer := dialFunc(func(_ context.Context, network, address string) (net.Conn, error) {
		if !listener.closed || network != "tcp4" || address != wantSecond {
			t.Errorf("dial %s %s with listener closed = %v", network, address, listener.closed)
		}
		return conn, nil
	})
	check := selfTest(listen, dialer)
	attempt := Attempt{StartedAt: time.Unix(0, 0)}
	if got := check(t.Context(), attempt); got[dimConnect] != "unexpected_accept" {
		t.Errorf("open port reported as %v", got)
	}
}

func TestSelfTestAllPortsOccupied(t *testing.T) {
	var attempts int
	listen := func(context.Context, string, string) (net.Listener, error) {
		attempts++
		return nil, syscall.EADDRINUSE
	}
	dialer := dialFunc(func(context.Context, string, string) (net.Conn, error) {
		t.Fatal("attempted to dial without proving the port was available")
		return nil, errors.New("unexpected dial")
	})
	check := selfTest(listen, dialer)
	attempt := Attempt{StartedAt: time.Unix(0, 0)}
	if got := check(t.Context(), attempt); attempts != selfTestPorts ||
		got[dimConnect] != "port_unavailable" {
		t.Errorf("result %v after %d bind attempts", got, attempts)
	}
}
