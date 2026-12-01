// Package dnsmsg implements the DNS wire format used by the DoH and black-box probes.
package dnsmsg

import (
	"encoding/binary"
	"errors"
	"io"
	"net/netip"
	"slices"
	"strings"
)

const (
	A          uint16 = 1
	AAAA       uint16 = 28
	cname      uint16 = 5
	headerSize        = 12
	maxMessage        = 65535
)

// Query encodes a recursive IN query.
func Query(id, typ uint16, name string) []byte {
	b := []byte{0, 0, 1, 0, 0, 1, 0, 0, 0, 0, 0, 0}
	binary.BigEndian.PutUint16(b[:2], id)
	for label := range strings.SplitSeq(strings.TrimSuffix(name, "."), ".") {
		labelLen := len(label)
		if labelLen > 255 {
			return nil
		}
		b = append(b, byte(labelLen))
		b = append(b, label...)
	}
	b = binary.BigEndian.AppendUint16(append(b, 0), typ)
	return append(b, 0, 1)
}

// ReadName decodes a DNS name, including backward compression pointers.
func ReadName(b []byte, off int) (string, int, bool) { return readName(b, off, false) }

//nolint:gocyclo // DNS compression is a single bounded parser.
func readName(
	b []byte,
	off int,
	strict bool,
) (string, int, bool) {
	var labels []string
	next := -1
	steps := 0
	length := 0
	for {
		if off < 0 || off >= len(b) || steps > 127 {
			return "", 0, false
		}
		steps++
		n := int(b[off])
		off++
		if n&0xc0 == 0xc0 {
			if off >= len(b) {
				return "", 0, false
			}
			ptr := ((n & 0x3f) << 8) | int(b[off])
			off++
			if ptr >= off-2 {
				return "", 0, false
			}
			if next < 0 {
				next = off
			}
			off = ptr
			continue
		}
		if n&0xc0 != 0 || n > 63 || off+n > len(b) {
			return "", 0, false
		}
		if n == 0 {
			if next < 0 {
				next = off
			}
			return strings.ToLower(strings.Join(labels, ".")), next, true
		}
		length += n + 1
		if length > 254 {
			return "", 0, false
		}
		label := string(b[off : off+n])
		if strict && strings.Contains(label, ".") {
			return "", 0, false
		}
		labels = append(labels, label)
		off += n
	}
}

// Message is a response to the query, with its answer section retained.
type Message struct {
	RCode     uint8
	Truncated bool
	name      string
	typ       uint16
	packet    []byte
	answers   []record
}

type record struct {
	owner string
	typ   uint16
	start int
	end   int
}

func questionEnd(b, q []byte, name string, typ uint16, strict bool) (int, bool) {
	if len(b) < headerSize || len(q) < headerSize || b[0] != q[0] || b[1] != q[1] ||
		b[2]&0xf8 != 0x80 || binary.BigEndian.Uint16(b[4:6]) != 1 {
		return 0, false
	}
	qname, off, ok := readName(b, headerSize, strict)
	return off + 4, ok && qname == name && off+4 <= len(b) &&
		binary.BigEndian.Uint16(b[off:off+2]) == typ && binary.BigEndian.Uint16(b[off+2:off+4]) == 1
}

// Parse checks the response ID, opcode, question and message framing. A
// truncated message may omit records, so only its header and question are checked.
func Parse(b, q []byte, name string, typ uint16) (Message, bool) {
	return parse(b, q, name, typ, true)
}

// MatchesDoHA preserves the DoH check's positive A-answer semantics.
func MatchesDoHA(b, q []byte, name string, expected netip.Addr) bool {
	message, ok := parse(b, q, name, A, false)
	return ok && !message.Truncated && message.RCode == 0 &&
		slices.Contains(message.Addresses(false), expected)
}

func parse(b, q []byte, name string, typ uint16, strict bool) (Message, bool) {
	name = strings.ToLower(strings.TrimSuffix(name, "."))
	off, ok := questionEnd(b, q, name, typ, strict)
	if !ok {
		return Message{}, false
	}
	message := Message{RCode: b[3] & 0x0f, Truncated: b[2]&2 != 0, name: name, typ: typ, packet: b}
	if message.Truncated {
		return message, true
	}
	an := int(binary.BigEndian.Uint16(b[6:8]))
	ns := int(binary.BigEndian.Uint16(b[8:10]))
	ar := int(binary.BigEndian.Uint16(b[10:12]))
	for i := range an + ns + ar {
		rec, class, ok := parseRecord(b, off, strict)
		if !ok {
			return Message{}, false
		}
		if i < an && class == 1 && (rec.typ == typ || rec.typ == cname) {
			if strict && !validAddressRecord(rec) {
				return Message{}, false
			}
			message.answers = append(message.answers, rec)
		}
		off = rec.end
	}
	return message, off == len(b)
}

func validAddressRecord(rec record) bool {
	length := rec.end - rec.start
	return (rec.typ != A || length == 4) && (rec.typ != AAAA || length == 16)
}

func parseRecord(b []byte, off int, strict bool) (record, uint16, bool) {
	owner, next, ok := readName(b, off, strict)
	if !ok || next+10 > len(b) {
		return record{}, 0, false
	}
	start := next + 10
	end := start + int(binary.BigEndian.Uint16(b[next+8:next+10]))
	return record{owner, binary.BigEndian.Uint16(b[next : next+2]), start, end},
		binary.BigEndian.Uint16(b[next+2 : next+4]), end <= len(b)
}

// Addresses returns IP records for the question name. Resolver lookups may
// also follow inline CNAMEs. Unrelated records never count as answers.
func (m Message) Addresses(followAliases bool) []netip.Addr {
	name := m.name
	if followAliases {
		name = m.canonicalName()
		if name == "" {
			return nil
		}
	}
	var addresses []netip.Addr
	for _, rec := range m.answers {
		if rec.owner != name || rec.typ != m.typ {
			continue
		}
		ip, ok := netip.AddrFromSlice(m.packet[rec.start:rec.end])
		if ok && (m.typ == A && ip.Is4() || m.typ == AAAA && ip.Is6()) {
			addresses = append(addresses, ip)
		}
	}
	return addresses
}

func (m Message) canonicalName() string {
	aliases := make(map[string]string)
	for _, rec := range m.answers {
		if rec.typ != cname {
			continue
		}
		target, end, ok := readName(m.packet, rec.start, true)
		if !ok || end != rec.end || target == "" {
			return ""
		}
		if previous, found := aliases[rec.owner]; found && previous != target {
			return ""
		}
		aliases[rec.owner] = target
	}
	name := m.name
	for range len(aliases) + 1 {
		next, ok := aliases[name]
		if !ok {
			return name
		}
		name = next
	}
	return ""
}

// WriteTCP writes one DNS message with its two-byte network-order length.
func WriteTCP(w io.Writer, b []byte) error {
	if len(b) < headerSize || len(b) > maxMessage {
		return errors.New("invalid DNS message length")
	}
	frame := binary.BigEndian.AppendUint16(
		make([]byte, 0, len(b)+2),
		uint16(len(b)), //nolint:gosec // Bounded above.
	)
	frame = append(frame, b...)
	n, err := w.Write(frame)
	if err == nil && n != len(frame) {
		return io.ErrShortWrite
	}
	return err
}

// ReadTCP reads one length-prefixed DNS message.
func ReadTCP(r io.Reader) ([]byte, error) {
	var header [2]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return nil, err
	}
	size := int(binary.BigEndian.Uint16(header[:]))
	if size < headerSize {
		return nil, errors.New("invalid DNS message length")
	}
	b := make([]byte, size)
	_, err := io.ReadFull(r, b)
	return b, err
}
