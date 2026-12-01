package probe

import (
	"context"
	"encoding/binary"
	"errors"
	"net"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zekihan/argus/internal/dnsmsg"
	"github.com/zekihan/argus/internal/result"
)

type dnsFixture struct {
	tcp, udp atomic.Int32
	addr     string
}

func newDNSFixture(t *testing.T) *dnsFixture {
	t.Helper()
	tcp := probeListener(t)
	udp, err := (&net.ListenConfig{}).ListenPacket(t.Context(), dnsUDP, tcp.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	fixture := &dnsFixture{addr: tcp.Addr().String()}
	var running sync.WaitGroup
	running.Go(func() {
		for {
			conn, err := tcp.Accept()
			if err != nil {
				return
			}
			fixture.tcp.Add(1)
			serveDNSFixture(conn)
		}
	})
	running.Go(func() {
		var buf [512]byte
		for {
			n, remote, err := udp.ReadFrom(buf[:])
			if err != nil {
				return
			}
			fixture.udp.Add(1)
			response := dnsFixtureReply(buf[:n], false)
			if response != nil {
				_, _ = udp.WriteTo(response, remote)
			}
		}
	})
	t.Cleanup(func() {
		_ = udp.Close()
		_ = tcp.Close()
		running.Wait()
	})
	return fixture
}

func serveDNSFixture(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(time.Second))
	query, err := dnsmsg.ReadTCP(conn)
	if err != nil {
		return
	}
	if response := dnsFixtureReply(query, true); response != nil {
		_ = dnsmsg.WriteTCP(conn, response)
	}
}

func dnsFixtureReply(query []byte, tcp bool) []byte {
	name, off, ok := dnsmsg.ReadName(query, 12)
	if !ok || off+4 > len(query) {
		return nil
	}
	typ := binary.BigEndian.Uint16(query[off : off+2])
	msg := slices.Clone(query)
	msg[2], msg[3] = 0x81, 0x80
	switch name {
	case "truncated.example":
		if !tcp {
			msg[2] |= 0x02
			binary.BigEndian.PutUint16(msg[6:8], 1)
			return msg
		}
	case "tcp-truncated.example":
		msg[2] |= 0x02
		return msg
	case "malformed.example":
		msg[0] ^= 1
		return msg
	case "wrong-question.example":
		msg[off+3] = 2
		return msg
	case "no-records.example":
		return msg
	case "refused.example":
		msg[3] |= 0x05
		return msg
	case "timeout.example":
		return nil
	}
	if name == "alias.example" {
		msg = appendDNSRecord(msg, 5, []byte{4, 'r', 'e', 'a', 'l', 0}, []byte{0xc0, 0x0c})
		return appendDNSFixtureIPs(msg, typ, []byte{4, 'r', 'e', 'a', 'l', 0})
	}
	return appendDNSFixtureIPs(msg, typ, []byte{0xc0, 0x0c})
}

func appendDNSFixtureIPs(msg []byte, typ uint16, owner []byte) []byte {
	for _, addr := range []string{"192.0.2.1", "192.0.2.2"} {
		if typ == dnsmsg.AAAA {
			addr = "2001:db8::1"
		}
		ip := netip.MustParseAddr(addr)
		msg = appendDNSRecord(msg, typ, ip.AsSlice(), owner)
		if typ == dnsmsg.AAAA {
			break
		}
	}
	return msg
}

func appendDNSRecord(packet []byte, typ uint16, data, owner []byte) []byte {
	count := binary.BigEndian.Uint16(packet[6:8])
	binary.BigEndian.PutUint16(packet[6:8], count+1)
	packet = append(packet, owner...)
	packet = binary.BigEndian.AppendUint16(packet, typ)
	packet = append(packet, 0, 1, 0, 0, 0, 0)
	packet = binary.BigEndian.AppendUint16(
		packet,
		uint16(len(data)), //nolint:gosec // Fixture records are small.
	)
	return append(packet, data...)
}

func TestDNSProbe(t *testing.T) {
	fixture := newDNSFixture(t)
	for _, tc := range []struct {
		name, protocol, record, rcode, answer string
		exact, allowed                        []string
	}{
		{"ok", dnsUDP, "A", result.OK, result.OK, []string{"192.0.2.2", "192.0.2.1"}, nil},
		{"ok", dnsTCP, "A", result.OK, result.OK, nil, []string{"192.0.2.1", "192.0.2.2", "192.0.2.3"}},
		{"ok", dnsUDP, "A", result.OK, "answer_mismatch(192.0.2.1, 192.0.2.2)", nil, []string{"192.0.2.1"}},
		{"ok", dnsUDP, "A", result.OK, "answer_mismatch(192.0.2.1, 192.0.2.2)", []string{"192.0.2.1"}, nil},
		{"ok", dnsTCP, "AAAA", result.OK, result.OK, []string{"2001:db8::1"}, nil},
		{"truncated", dnsUDP, "A", result.OK, result.OK, nil, nil},
		{"tcp-truncated", dnsTCP, "A", codeInvalid, result.NA, nil, nil},
		{"malformed", dnsUDP, "A", codeInvalid, result.NA, nil, nil},
		{"wrong-question", dnsTCP, "A", codeInvalid, result.NA, nil, nil},
		{"no-records", dnsUDP, "A", result.OK, "no_answers", nil, nil},
		{"refused", dnsUDP, "A", "dns_rcode(5)", result.NA, nil, nil},
	} {
		t.Run(tc.name+"/"+tc.protocol+"/"+tc.record, func(t *testing.T) {
			before := fixture.tcp.Load()
			p, err := NewDNS(DNSConfig{
				Server:   fixture.addr,
				Name:     tc.name + ".EXAMPLE.",
				Type:     tc.record,
				Protocol: tc.protocol,
				Exact:    tc.exact,
				Allowed:  tc.allowed,
			}, nil)
			if err != nil {
				t.Fatal(err)
			}
			want := map[string]string{
				dimConnect: result.OK,
				dimRCode:   tc.rcode,
				dimAnswer:  tc.answer,
				dimLatency: result.NA,
			}
			expectDimensions(t, executeProbe(t, p), want)
			if tc.name == "truncated" && fixture.tcp.Load() != before+1 {
				t.Error("UDP truncation did not trigger one TCP exchange")
			}
		})
	}

	p, err := NewDNS(DNSConfig{Server: fixture.addr, Name: "timeout.example", Type: "A"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Millisecond)
	defer cancel()
	expectDimensions(t, p(ctx, Attempt{}), map[string]string{dimRCode: reasonTimeout})
}

func TestPublicResolver(t *testing.T) {
	fixture := newDNSFixture(t)
	resolver, err := NewResolver("public", []string{fixture.addr}, nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := resolver.LookupNetIP(t.Context(), "ip", "alias.example")
	want := []netip.Addr{
		netip.MustParseAddr(
			"192.0.2.1",
		),
		netip.MustParseAddr("192.0.2.2"),
		netip.MustParseAddr("2001:db8::1"),
	}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("dual-stack lookup = %v, %v", got, err)
	}
	got, err = resolver.LookupNetIP(t.Context(), "ip6", "alias.example")
	if err != nil || !slices.Equal(got, want[2:]) {
		t.Fatalf("IPv6 lookup = %v, %v", got, err)
	}
	if fixture.tcp.Load() != 3 || fixture.udp.Load() != 0 {
		t.Errorf("DNS exchanges = %d TCP, %d UDP", fixture.tcp.Load(), fixture.udp.Load())
	}
}

func TestPublicResolverHedges(t *testing.T) {
	for _, tc := range []struct {
		name, first, second string
		wantCalls           int
		elapsed             time.Duration
		wantErr             error
	}{
		{"silent first", "timeout", "alias", 2, 500 * time.Millisecond, nil},
		{"good first", "alias", "timeout", 1, 0, nil},
		{"invalid first", "wrong-question", "alias", 2, 0, nil},
		{"both refused", "refused", "refused", 2, 0, errDNSRCode},
		{"both silent", "timeout", "timeout", 2, 3 * time.Second, context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				testHedgedLookup(
					t,
					[]string{tc.first, tc.second},
					tc.wantCalls,
					tc.elapsed,
					tc.wantErr,
				)
			})
		})
	}
}

func testHedgedLookup(
	t *testing.T, replies []string, wantCalls int, elapsed time.Duration, wantErr error,
) {
	t.Helper()
	servers := []string{"first", "second"}
	calls := make(chan string, len(servers))
	dialer := probeDialFunc(func(ctx context.Context, network, server string) (net.Conn, error) {
		if network != dnsTCP {
			t.Errorf("unexpected resolver protocol %s", network)
		}
		calls <- server
		client, peer := net.Pipe()
		go func() {
			defer peer.Close()
			query, err := dnsmsg.ReadTCP(peer)
			if err != nil {
				return
			}
			reply := dnsFixtureReply(query, true)
			switch replies[slices.Index(servers, server)] {
			case "timeout":
				<-ctx.Done()
			case "refused":
				reply[3] |= 5
				_ = dnsmsg.WriteTCP(peer, reply)
			case "wrong-question":
				reply[0] ^= 1
				_ = dnsmsg.WriteTCP(peer, reply)
			default:
				_ = dnsmsg.WriteTCP(peer, reply)
			}
		}()
		return client, nil
	})
	r := publicResolver{servers: servers, dialer: dialer}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	start := time.Now()
	addresses, err := r.LookupNetIP(ctx, "ip4", "alias.example")
	if !errors.Is(err, wantErr) || (wantErr == nil && len(addresses) != 2) {
		t.Fatalf("lookup = (%v, %v), want error %v", addresses, err, wantErr)
	}
	if got := time.Since(start); got != elapsed {
		t.Fatalf("lookup took %s, want %s", got, elapsed)
	}
	synctest.Wait()
	if len(calls) != wantCalls || <-calls != servers[0] ||
		(wantCalls == 2 && <-calls != servers[1]) {
		t.Fatal("unexpected query sequence")
	}
}
