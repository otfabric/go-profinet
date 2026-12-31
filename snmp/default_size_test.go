// SPDX-License-Identifier: MIT

package snmp

import "testing"

// TestDefaultMaxMessageSize: without a configured size a response has at
// most DefaultMaxMessageSize octets: a GetBulk is cut to what fits.
func TestDefaultMaxMessageSize(t *testing.T) {
	a := newTestAgent(t, Config{MIB: testMIB(t, func() Stats { return Stats{} })})
	if a.cfg.MaxMessageSize != DefaultMaxMessageSize {
		t.Fatalf("MaxMessageSize %d", a.cfg.MaxMessageSize)
	}
	resp := &Message{Version: Version2c, Community: []byte("public"), PDU: PDU{Type: PDUResponse}}
	value := func(n int) []VarBind {
		return []VarBind{{Name: OID{1, 3, 6, 1}, Value: Value{Type: TypeOctetString, Bytes: make([]byte, n)}}}
	}
	n := 0
	for ; ; n++ {
		if _, ok := a.encode(resp, value(n)); !ok {
			break
		}
	}
	b, _ := a.encode(resp, value(n-1))
	if len(b) != DefaultMaxMessageSize {
		t.Errorf("the largest response has %d octets, want %d", len(b), DefaultMaxMessageSize)
	}
}

// TestPortNumberBound: a port of number 4096, the largest LldpPortNumber, has a row in the
// LLDP tables, and one above it has none.
func TestPortNumberBound(t *testing.T) {
	for _, tc := range []struct {
		port int32
		ok   bool
	}{{0, false}, {1, true}, {4096, true}, {4097, false}} {
		if _, _, ok := lldpRowIndex(LLDPRemote{LocalPortNum: tc.port, Index: 1}); ok != tc.ok {
			t.Errorf("port %d: row %v", tc.port, ok)
		}
	}
}

// TestLengthOctetsBound: a length of four octets is read, and
// one of more is refused whatever its value.
func TestLengthOctetsBound(t *testing.T) {
	tlv := func(n int) []byte {
		b := append([]byte{tagSequence, 0x80 | byte(n)}, make([]byte, n)...)
		b[len(b)-1] = 1
		return append(b, 7)
	}
	if _, c, _, err := readTLV(tlv(4)); err != nil || len(c) != 1 || c[0] != 7 {
		t.Errorf("at the limit: % x, %v", c, err)
	}
	if _, _, _, err := readTLV(tlv(5)); err == nil {
		t.Error("one length octet more is taken")
	}
}
