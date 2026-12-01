package probe

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"io"
	"maps"
	"net"
	"net/netip"
	"slices"
	"strings"

	"github.com/zekihan/argus/internal/dnsmsg"
	"github.com/zekihan/argus/internal/result"
)

const (
	dimRCode  = "rcode"
	dimAnswer = "answer"
	dnsTCP    = "tcp"
	dnsUDP    = "udp"
)

var (
	errNoAddresses = errors.New("no addresses")
	errInvalidDNS  = errors.New("invalid DNS response")
	errDNSRCode    = errors.New("DNS lookup failed")
)

// DNSConfig addresses a DNS server directly. Exact and Allowed are mutually
// exclusive. Without either, a nonempty set of answers is required.
type DNSConfig struct {
	Server       string // IP with optional port, defaults to 53.
	Protocol     string // udp or tcp; defaults to udp.
	Name         string
	Type         string // A or AAAA.
	IPFamily     string
	Exact        []string
	Allowed      []string
	MaxLatencyMs int
}

type dnsQuestion struct {
	name string
	typ  uint16
}

func NewDNS(config DNSConfig, dialer Dialer) (Probe, error) {
	if config.Protocol == "" {
		config.Protocol = dnsUDP
	}
	if config.Protocol != dnsTCP && config.Protocol != dnsUDP {
		return nil, errors.New("invalid DNS protocol")
	}
	server, err := dnsServer(config.Server, config.IPFamily)
	if err != nil {
		return nil, err
	}
	q, err := newDNSQuestion(config.Name, config.Type)
	if err != nil {
		return nil, err
	}
	expected, err := dnsExpected(config, q.typ)
	if err != nil {
		return nil, err
	}
	if !validLatencyLimit(config.MaxLatencyMs) {
		return nil, errors.New("invalid DNS latency limit")
	}
	if dialer == nil {
		dialer = &net.Dialer{}
	}
	return func(ctx context.Context, attempt Attempt) map[string]string {
		return q.sample(ctx, attempt, dialer, server, config, expected)
	}, nil
}

func (q dnsQuestion) sample(
	ctx context.Context, attempt Attempt, dialer Dialer, server string, config DNSConfig,
	expected map[netip.Addr]struct{},
) map[string]string {
	values := dimensions(dimConnect, dimRCode, dimAnswer, dimLatency)
	resp, err := q.exchange(ctx, dialer, server, config.Protocol, values)
	if err == nil && resp.Truncated && config.Protocol == dnsUDP {
		resp, err = q.exchange(ctx, dialer, server, dnsTCP, values)
	}
	if err != nil || resp.Truncated {
		if values[dimConnect] == result.OK {
			values[dimRCode] = failureCode(ctx, err, codeInvalid)
		}
		return values
	}
	latency(attempt, config.MaxLatencyMs, values)
	values[dimRCode] = rcodeResult(resp.RCode)
	if resp.RCode == 0 {
		addresses := resp.Addresses(false)
		values[dimAnswer] = dnsAnswer(addresses, expected, config.Exact != nil)
		if attempt.details != nil {
			attempt.details.DNSAnswers = answersForSample(addresses)
		}
	}
	return values
}

func answersForSample(addresses []netip.Addr) []string {
	answers := make([]string, 0, len(addresses))
	for _, address := range addresses {
		answers = append(answers, address.String())
	}
	slices.Sort(answers)
	answers = slices.Compact(answers)
	return answers[:min(len(answers), 16)]
}

func dnsServer(server, family string) (string, error) {
	if literalHost(server) {
		server = net.JoinHostPort(server, "53")
	}
	target, err := newTCPProbe(TCPConfig{Address: server, IPFamily: family})
	if err != nil || !target.literal.IsValid() || target.literal.Zone() != "" {
		return "", errors.New("invalid DNS server address")
	}
	return net.JoinHostPort(target.literal.Unmap().String(), target.port), nil
}

func newDNSQuestion(name, recordType string) (dnsQuestion, error) {
	name = strings.TrimSuffix(name, ".")
	if name == "" || len(name) > 253 {
		return dnsQuestion{}, errors.New("invalid DNS question name")
	}
	for label := range strings.SplitSeq(name, ".") {
		if len(label) == 0 || len(label) > 63 || strings.ContainsAny(label, "\x00\r\n") {
			return dnsQuestion{}, errors.New("invalid DNS question label")
		}
	}
	switch recordType {
	case "A":
		return dnsQuestion{name, dnsmsg.A}, nil
	case "AAAA":
		return dnsQuestion{name, dnsmsg.AAAA}, nil
	default:
		return dnsQuestion{}, errors.New("invalid DNS record type")
	}
}

func dnsExpected(config DNSConfig, typ uint16) (map[netip.Addr]struct{}, error) {
	if config.Exact != nil && config.Allowed != nil {
		return nil, errors.New("DNS answer modes are mutually exclusive")
	}
	addresses := config.Allowed
	if config.Exact != nil {
		addresses = config.Exact
	}
	if addresses != nil && len(addresses) == 0 {
		return nil, errors.New("DNS answer set is empty")
	}
	expected := make(map[netip.Addr]struct{}, len(addresses))
	for _, v := range addresses {
		ip, err := netip.ParseAddr(v)
		if err != nil || ip.Zone() != "" || ip.Is4() != (typ == dnsmsg.A) {
			return nil, errors.New("invalid expected DNS address")
		}
		expected[ip] = struct{}{}
	}
	return expected, nil
}

func dnsAnswer(addresses []netip.Addr, expected map[netip.Addr]struct{}, exact bool) string {
	if len(addresses) == 0 {
		return "no_answers"
	}
	if len(expected) == 0 {
		return result.OK
	}
	actual := make(map[netip.Addr]struct{}, len(addresses))
	for _, ip := range addresses {
		actual[ip] = struct{}{}
	}
	if exact && maps.Equal(actual, expected) || !exact && dnsSubset(actual, expected) {
		return result.OK
	}
	ips := slices.SortedFunc(maps.Keys(actual), netip.Addr.Compare)
	params := make([]result.Param, 0, min(len(ips), 16))
	for _, ip := range ips[:cap(params)] {
		params = append(params, result.Name(ip.String()))
	}
	return result.Reason("answer_mismatch", params...)
}

func dnsSubset(actual, expected map[netip.Addr]struct{}) bool {
	for ip := range actual {
		if _, ok := expected[ip]; !ok {
			return false
		}
	}
	return true
}

func rcodeResult(code uint8) string {
	if code == 0 {
		return result.OK
	}
	return result.Reason("dns_rcode", result.Int(int64(code)))
}

func (q dnsQuestion) exchange(
	ctx context.Context, dialer Dialer, server, protocol string, values map[string]string,
) (dnsmsg.Message, error) {
	var id [2]byte
	rand.Read(id[:])
	query := dnsmsg.Query(binary.BigEndian.Uint16(id[:]), q.typ, q.name)
	conn, err := dialer.DialContext(ctx, protocol, server)
	if err != nil {
		if values != nil {
			values[dimConnect] = failureCode(ctx, err, codeConnect)
		}
		return dnsmsg.Message{}, err
	}
	defer func() { _ = conn.Close() }()
	if values != nil {
		values[dimConnect] = result.OK
	}
	stop, err := bindConn(ctx, conn)
	if err != nil {
		return dnsmsg.Message{}, err
	}
	defer stop()
	body, err := exchangeDNS(conn, protocol, query)
	if err != nil {
		return dnsmsg.Message{}, err
	}
	resp, ok := dnsmsg.Parse(body, query, q.name, q.typ)
	if !ok {
		return dnsmsg.Message{}, errInvalidDNS
	}
	return resp, nil
}

func exchangeDNS(conn net.Conn, protocol string, query []byte) ([]byte, error) {
	if protocol == dnsTCP {
		if err := dnsmsg.WriteTCP(conn, query); err != nil {
			return nil, err
		}
		return dnsmsg.ReadTCP(conn)
	}
	n, err := conn.Write(query)
	if err != nil {
		return nil, err
	}
	if n != len(query) {
		return nil, io.ErrShortWrite
	}
	var packet [65535]byte
	n, err = conn.Read(packet[:])
	return packet[:n], err
}
