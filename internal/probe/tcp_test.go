package probe

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/netip"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zekihan/argus/internal/result"
)

type resolveFunc func(context.Context, string, string) ([]netip.Addr, error)

func (f resolveFunc) LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error) {
	return f(ctx, network, host)
}

type dialFunc func(context.Context, string, string) (net.Conn, error)

func (f dialFunc) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	return f(ctx, network, address)
}

type testConn struct {
	net.Conn
	io.Reader
	io.Writer
}

func (c *testConn) Read(p []byte) (int, error) { return c.Reader.Read(p) }

func (c *testConn) Write(p []byte) (int, error) { return c.Writer.Write(p) }

func (*testConn) Close() error { return nil }

func (*testConn) SetDeadline(time.Time) error { return nil }

type errIO struct{ err error }

func (e errIO) Read([]byte) (int, error) { return 0, e.err }

func (e errIO) Write([]byte) (int, error) { return 0, e.err }

func buildTCP(t *testing.T, config TCPConfig, resolver Resolver, dialer Dialer) Probe {
	t.Helper()
	check, err := NewTCP(config, resolver, dialer)
	if err != nil {
		t.Fatal(err)
	}
	return check
}

func evaluateTCP(t *testing.T, check Probe) map[string]string {
	t.Helper()
	start := time.Now()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	return check(ctx, Attempt{StartedAt: start})
}

func listenLoopback(t *testing.T) net.Listener {
	t.Helper()
	var config net.ListenConfig
	listener, err := config.Listen(t.Context(), "tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	return listener
}

func serveTCP(listener net.Listener, send, reply string) error {
	conn, err := listener.Accept()
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		return err
	}
	got := make([]byte, len(send))
	if _, err := io.ReadFull(conn, got); err != nil {
		return err
	}
	if string(got) != send {
		return errors.New("unexpected request")
	}
	if reply != "" {
		_, err = io.WriteString(conn, reply)
	}
	return err
}

func TestTCPLoopback(t *testing.T) {
	for _, tt := range []struct {
		name, send, prefix, contains, reply, wantReply string
	}{
		{name: "connect only", wantReply: result.NA},
		{name: "send only", send: "ping", wantReply: result.OK},
		{name: "prefix only", prefix: "pong", reply: "pong!", wantReply: result.OK},
		{name: "request and reply", send: "ping", prefix: "pong", reply: "pong!", wantReply: result.OK},
		{name: "redis", send: "PING\r\n", contains: "NOAUTH", reply: "-ERR NOAUTH Authentication required.\r\n", wantReply: result.OK},
		{name: "missing substring", contains: "NOAUTH", reply: "+PONG\r\n", wantReply: "contains_mismatch"},
		{name: "mismatch", send: "ping", prefix: "pong", reply: "wrong", wantReply: "prefix_mismatch"},
		{name: "short reply", prefix: "pong", reply: "po", wantReply: "prefix_mismatch"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			listener := listenLoopback(t)
			server := make(chan error, 2)
			go func() {
				for range 2 {
					server <- serveTCP(listener, tt.send, tt.reply)
				}
			}()
			check := buildTCP(t, TCPConfig{
				Address: listener.Addr().
					String(),
				Send:           tt.send,
				ExpectPrefix:   tt.prefix,
				ExpectContains: tt.contains,
			}, nil, nil)
			want := tcpDimensions()
			want[dimConnect], want[dimReply] = result.OK, tt.wantReply
			for range 2 {
				attempt := Attempt{StartedAt: time.Now(), details: &Details{}}
				ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
				got := check(ctx, attempt)
				cancel()
				if !maps.Equal(got, want) {
					t.Fatalf("results %v, want %v", got, want)
				}
				timings := attempt.details.Timings
				if timings.ConnectMS == nil ||
					(timings.ResponseMS == nil) != (tt.wantReply == result.NA) {
					t.Fatalf("TCP timings: %+v", timings)
				}
				select {
				case err := <-server:
					if err != nil {
						t.Fatal(err)
					}
				case <-time.After(2 * time.Second):
					t.Fatal("server did not observe a new connection")
				}
			}
		})
	}
}

func TestTCPReasonCodes(t *testing.T) {
	privateErr := errors.New("private error text")
	for _, tt := range []struct {
		name, dim, code string
		err             error
	}{
		{name: "resolver", dim: dimResolve, code: "resolve_failed", err: privateErr},
		{name: "resolver timeout", dim: dimResolve, code: reasonTimeout, err: syscall.ETIMEDOUT},
		{name: "refused", dim: dimConnect, code: reasonRefused, err: syscall.ECONNREFUSED},
		{name: "no network", dim: dimConnect, code: "unreachable", err: syscall.ENETUNREACH},
		{name: "no route", dim: dimConnect, code: "unreachable", err: syscall.EHOSTUNREACH},
		{name: "dial failure", dim: dimConnect, code: "connect_failed", err: privateErr},
		{name: "write failure", dim: dimReply, code: "send_failed", err: privateErr},
		{name: "read failure", dim: dimReply, code: "reply_failed", err: privateErr},
		{name: "reset", dim: dimReply, code: "reset", err: syscall.ECONNRESET},
		{name: "broken pipe", dim: dimReply, code: "reset", err: syscall.EPIPE},
	} {
		t.Run(tt.name, func(t *testing.T) {
			config := TCPConfig{Address: "tcp.example:1234", ExpectPrefix: "pong"}
			if tt.name == "write failure" || tt.name == "broken pipe" {
				config.Send = "ping"
			}
			err := fmt.Errorf("private context: %w", tt.err)
			resolver := resolveFunc(func(context.Context, string, string) ([]netip.Addr, error) {
				if tt.dim == dimResolve {
					return nil, err
				}
				return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
			})
			dialer := dialFunc(func(context.Context, string, string) (net.Conn, error) {
				if tt.dim == dimConnect {
					return nil, err
				}
				failure := errIO{err: err}
				return &testConn{Reader: failure, Writer: failure}, nil
			})

			check := buildTCP(t, config, resolver, dialer)
			want := tcpDimensions()
			if tt.dim != dimResolve {
				want[dimResolve] = result.OK
			}
			if tt.dim == dimReply {
				want[dimConnect] = result.OK
			}
			want[tt.dim] = tt.code
			if got := evaluateTCP(t, check); !maps.Equal(got, want) {
				t.Errorf("results %v, want %v", got, want)
			}
		})
	}
}

func TestTCPBlackholedDialTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dial := dialFunc(func(ctx context.Context, _, _ string) (net.Conn, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		})
		item := Item{
			ID: "tcp/blackhole", Interval: time.Hour,
			Probe: buildTCP(t, TCPConfig{Address: "192.0.2.1:1234"}, nil, dial),
		}
		s, samples := newScheduler(t, []Item{item}, 0, nil)
		s.QueueNow(item.ID)
		defer startScheduler(t, s)()
		<-time.After(DefaultTimeout)
		synctest.Wait()

		sample := takeSample(t, samples)
		if sample.Healthy || len(sample.Failures) != 1 ||
			sample.Failures[dimConnect] != reasonTimeout || sample.Latency != DefaultTimeout {
			t.Fatalf("unexpected sample %+v", sample)
		}
	})
}

func TestTCPReplyCancellationAndTimeout(t *testing.T) {
	for _, tt := range []struct {
		name    string
		timeout time.Duration
		code    string
	}{
		{name: "cancel while reading", timeout: time.Minute, code: "reply_failed"},
		{name: "read deadline", timeout: time.Second, code: reasonTimeout},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client, server := net.Pipe()
				defer func() { _ = server.Close() }()
				check := buildTCP(t, TCPConfig{
					Address: "192.0.2.1:1234", ExpectPrefix: "pong",
				}, nil, dialFunc(func(context.Context, string, string) (net.Conn, error) {
					return client, nil
				}))
				ctx, cancel := context.WithTimeout(t.Context(), tt.timeout)
				defer cancel()
				start := time.Now()
				done := make(chan map[string]string, 1)
				go func() {
					done <- check(ctx, Attempt{StartedAt: start})
				}()
				synctest.Wait()
				select {
				case got := <-done:
					t.Fatalf("probe returned before interruption: %v", got)
				default:
				}
				if tt.code == reasonTimeout {
					<-time.After(tt.timeout)
				} else {
					cancel()
				}
				synctest.Wait()
				select {
				case got := <-done:
					if got[dimReply] != tt.code {
						t.Errorf("reply %v, want %v", got[dimReply], tt.code)
					}
				default:
					t.Fatal("probe still blocked after cancellation")
				}
			})
		})
	}
}

func TestTCPPayloadBound(t *testing.T) {
	prefix := strings.Repeat("a", maxReply)
	const tail = "unread bytes"
	reader := strings.NewReader(prefix + tail)
	config := TCPConfig{Address: "192.0.2.1:1234", ExpectPrefix: prefix}
	dial := dialFunc(func(context.Context, string, string) (net.Conn, error) {
		return &testConn{Reader: reader}, nil
	})
	if got := evaluateTCP(t, buildTCP(t, config, nil, dial)); got[dimReply] != result.OK ||
		reader.Len() != len(tail) {
		t.Errorf("reply %v, unread bytes %d", got[dimReply], reader.Len())
	}
	config.ExpectPrefix += "a"
	if _, err := NewTCP(config, nil, dial); err == nil {
		t.Error("accepted a prefix longer than 4096 bytes")
	}
}

func TestTCPContainsAcrossReadsWithinLimit(t *testing.T) {
	const needle = "NOAUTH"
	for _, tc := range []struct {
		name    string
		padding int
		want    string
	}{
		{"ends at limit", maxReply - len(needle), result.OK},
		{"crosses limit", maxReply - len(needle) + 1, "contains_mismatch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first := strings.NewReader(strings.Repeat("a", tc.padding) + "NO")
			last := strings.NewReader("AUTH" + strings.Repeat("z", maxReply))
			dial := dialFunc(func(context.Context, string, string) (net.Conn, error) {
				return &testConn{Reader: io.MultiReader(first, last)}, nil
			})
			cfg := TCPConfig{Address: "192.0.2.1:1234", ExpectContains: needle}
			got := evaluateTCP(t, buildTCP(t, cfg, nil, dial))
			if got[dimReply] != tc.want || first.Len()+last.Len() != tc.padding+len(needle) {
				t.Fatalf("reply %v, unread bytes %d", got[dimReply], first.Len()+last.Len())
			}
		})
	}
	for _, cfg := range []TCPConfig{
		{Address: "192.0.2.1:1234", ExpectContains: strings.Repeat("a", maxReply+1)},
		{Address: "192.0.2.1:1234", ExpectContains: needle, ExpectPrefix: "-"},
	} {
		if _, err := NewTCP(cfg, nil, nil); err == nil {
			t.Error("accepted an invalid reply expectation")
		}
	}
}

func TestTCPLatencyLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dial := dialFunc(func(context.Context, string, string) (net.Conn, error) {
			<-time.After(50 * time.Millisecond)
			return &testConn{}, nil
		})
		for _, tt := range []struct {
			limit int
			want  string
		}{
			{limit: 0, want: result.NA},
			{limit: 49, want: "latency_exceeded"},
			{limit: 50, want: result.OK},
		} {
			check := buildTCP(t, TCPConfig{
				Address: "192.0.2.1:1234", MaxLatencyMs: tt.limit,
			}, nil, dial)
			if got := evaluateTCP(t, check)[dimLatency]; got != tt.want {
				t.Errorf("limit %d ms: latency %q, want %q", tt.limit, got, tt.want)
			}
		}
	})
}

func TestTCPAddressFamiliesAndConnectTo(t *testing.T) {
	for _, tt := range []struct {
		name, family, connectTo, lookup, network, address string
	}{
		{name: "default", lookup: "ip", network: "tcp6", address: "[2001:db8::1]:1234"},
		{name: "IPv4", family: "4", lookup: "ip4", network: "tcp4", address: "192.0.2.1:1234"},
		{name: "IPv6", family: "6", lookup: "ip6", network: "tcp6", address: "[2001:db8::1]:1234"},
		{name: "direct", family: "any", connectTo: "192.0.2.2", network: "tcp4", address: "192.0.2.2:1234"},
		{name: "direct v6", family: "6", connectTo: "2001:db8::2", network: "tcp6", address: "[2001:db8::2]:1234"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var lookups, dials int
			resolver := resolveFunc(
				func(_ context.Context, network, host string) ([]netip.Addr, error) {
					lookups++
					if network != tt.lookup || host != "tcp.example" {
						t.Errorf("lookup %q %q", network, host)
					}
					return []netip.Addr{
						netip.MustParseAddr("2001:db8::1"),
						netip.MustParseAddr("::ffff:192.0.2.1"),
					}, nil
				},
			)
			dialer := dialFunc(func(_ context.Context, network, address string) (net.Conn, error) {
				dials++
				if network != tt.network || address != tt.address {
					t.Errorf("dial %q %q, want %q %q", network, address, tt.network, tt.address)
				}
				return &testConn{}, nil
			})
			check := buildTCP(t, TCPConfig{
				Address: "tcp.example:1234", IPFamily: tt.family, ConnectTo: tt.connectTo,
			}, resolver, dialer)
			wantResolve, wantLookups := result.OK, 1
			if tt.connectTo != "" {
				wantResolve, wantLookups = result.NA, 0
			}
			dims := evaluateTCP(t, check)
			if dims[dimResolve] != wantResolve || dims[dimConnect] != result.OK ||
				lookups != wantLookups || dials != 1 {
				t.Errorf("results %v, lookups %d, dials %d", dims, lookups, dials)
			}
		})
	}
}

func TestTCPDualStackFallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		resolver := resolveFunc(func(context.Context, string, string) ([]netip.Addr, error) {
			return []netip.Addr{
				netip.MustParseAddr("2001:db8::1"), netip.MustParseAddr("192.0.2.1"),
			}, nil
		})
		dialer := dialFunc(func(ctx context.Context, network, _ string) (net.Conn, error) {
			if network == "tcp6" {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return &testConn{}, nil
		})
		start := time.Now()
		check := buildTCP(t, TCPConfig{Address: "tcp.example:1234"}, resolver, dialer)
		if dims := evaluateTCP(t, check); dims[dimResolve] != result.OK ||
			dims[dimConnect] != result.OK || time.Since(start) != time.Second {
			t.Errorf("fallback produced %v after %v", dims, time.Since(start))
		}
	})
}

func TestTCPNoAddressForFamily(t *testing.T) {
	resolver := resolveFunc(func(context.Context, string, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("192.0.2.1")}, nil
	})
	dialer := dialFunc(func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("unexpected dial")
	})
	check := buildTCP(t, TCPConfig{Address: "tcp.example:1234", IPFamily: "6"}, resolver, dialer)
	want := tcpDimensions()
	want[dimResolve] = "no_addresses"
	if got := evaluateTCP(t, check); !maps.Equal(got, want) {
		t.Errorf("results %v, want %v", got, want)
	}
}

func TestTCPRejectsInvalidConfig(t *testing.T) {
	for _, config := range []TCPConfig{
		{Address: "tcp.example"},
		{Address: "tcp.example:0"},
		{Address: "tcp.example:65536"},
		{Address: "tcp.example:1234", IPFamily: "ip4"},
		{Address: "tcp.example:1234", ConnectTo: "other.example"},
		{Address: "tcp.example:1234", IPFamily: "6", ConnectTo: "192.0.2.1"},
		{Address: "192.0.2.1:1234", IPFamily: "6"},
		{Address: "tcp.example:1234", MaxLatencyMs: -1},
	} {
		if _, err := NewTCP(config, nil, nil); err == nil {
			t.Errorf("accepted invalid config %+v", config)
		}
	}
}
