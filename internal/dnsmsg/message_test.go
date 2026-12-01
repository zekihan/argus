package dnsmsg

import (
	"bytes"
	"encoding/binary"
	"io"
	"net/netip"
	"testing"
)

func TestStrictQuestionLabelBoundaries(t *testing.T) {
	query := Query(7, A, "a.b")
	res := bytes.Clone(query)
	res[2] = 0x81
	binary.BigEndian.PutUint16(res[6:8], 1)
	copy(res[12:17], []byte{3, 'a', '.', 'b', 0})
	res = append(res, 0xc0, 0x0c, 0, 1, 0, 1, 0, 0, 0, 0, 0, 4, 192, 0, 2, 1)
	if _, ok := Parse(res, query, "a.b", A); ok {
		t.Fatal("accepted a response with a different question label boundary")
	}
	if !MatchesDoHA(res, query, "a.b", netip.MustParseAddr("192.0.2.1")) {
		t.Fatal("the existing DoH decoder's name behavior changed")
	}
}

func TestTCPFrame(t *testing.T) {
	query := Query(7, AAAA, "fixture.example")
	var wire bytes.Buffer
	if err := WriteTCP(&wire, query); err != nil {
		t.Fatal(err)
	}
	got, err := ReadTCP(&wire)
	if err != nil || !bytes.Equal(got, query) || wire.Len() != 0 {
		t.Fatalf("frame decode = %x, %v", got, err)
	}
	if err := WriteTCP(io.Discard, query[:2]); err == nil {
		t.Error("accepted a short outbound message")
	}
	if _, err := ReadTCP(bytes.NewReader([]byte{0, 1})); err == nil {
		t.Error("accepted a short inbound message")
	}
	if _, err := ReadTCP(bytes.NewReader([]byte{0, 12, 42})); err == nil {
		t.Error("accepted a partial frame")
	}
}
