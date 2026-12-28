package bridge

import (
	"encoding/binary"
	"net"
	"testing"
	"time"
)

func TestRelayTimeout(t *testing.T) {
	s := RelayServer{token: 7, peers: make(map[relayKey]*relayPeer)}
	now := time.Now()
	a := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 12345}
	b := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 12346}
	check := func(at time.Time, from *net.UDPAddr, kind byte, src, dst uint32, payload []byte, wantKind, wantCode byte) {
		t.Helper()
		data, err := EncodeCVLR(kind, 1, src, dst, 0, payload)
		if err != nil {
			t.Fatal(err)
		}
		out := s.handle(data, from, at)
		if len(out) != 1 {
			t.Fatalf("got %d replies", len(out))
		}
		p, err := DecodeCVLR(out[0].data)
		if err != nil || p.Kind != wantKind {
			t.Fatalf("reply %+v, expected kind %d, err=%v", p, wantKind, err)
		}
		if wantCode != 0 && (len(p.Payload) != 1 || p.Payload[0] != wantCode) {
			t.Fatalf("reply code %v, expected %d", p.Payload, wantCode)
		}
	}
	var token [8]byte
	binary.BigEndian.PutUint64(token[:], s.token)
	check(now, a, CVLRKindRegister, 1, 0, token[:], CVLRKindRegisterOK, 0)
	check(now, b, CVLRKindRegister, 2, 0, token[:], CVLRKindRegisterOK, 0)
	expiry := now.Add(45 * time.Second)
	check(expiry.Add(-time.Nanosecond), a, CVLRKindHeartbeat, 1, 0, nil, CVLRKindHeartbeatAck, 0)
	check(expiry, a, CVLRKindData, 1, 2, nil, CVLRKindError, CVLRErrNoPeer)
	check(expiry, b, CVLRKindHeartbeat, 2, 0, nil, CVLRKindError, CVLRErrUnregAddr)
	s.reap(expiry)
	if _, ok := s.peers[relayKey{1, 2}]; ok || len(s.peers) != 1 {
		t.Fatalf("reap left unexpected peers: %v", s.peers)
	}
}

func TestRelayIPv4DropsOversizedDatagrams(t *testing.T) {
	if _, err := StartRelay("127.0.0.1:0", 0); err == nil {
		t.Fatal("started a production relay without a token")
	}
	s, err := StartRelay("0.0.0.0:0", 7)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if !s.LocalAddr().IP.Equal(net.IPv4zero) {
		t.Fatalf("unexpected listen address: %v", s.LocalAddr())
	}
	dest := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: s.LocalAddr().Port}
	connect := func() *net.UDPConn {
		t.Helper()
		c, err := net.DialUDP("udp4", nil, dest)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		return c
	}
	send := func(c *net.UDPConn, p []byte) {
		t.Helper()
		if _, err := c.Write(p); err != nil {
			t.Fatal(err)
		}
	}
	read := func(c *net.UDPConn) CVLRPacket {
		t.Helper()
		_ = c.SetReadDeadline(time.Now().Add(time.Second))
		var buf [2048]byte
		n, err := c.Read(buf[:])
		if err != nil {
			t.Fatal(err)
		}
		p, err := DecodeCVLR(buf[:n])
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	a, b := connect(), connect()
	var token [8]byte
	binary.BigEndian.PutUint64(token[:], 7)
	for i, c := range []*net.UDPConn{a, b} {
		frame, _ := EncodeCVLR(CVLRKindRegister, 1, uint32(i+1), 0, 0, token[:])
		send(c, frame)
		if p := read(c); p.Kind != CVLRKindRegisterOK {
			t.Fatalf("unexpected registration reply: %+v", p)
		}
	}
	exact, _ := EncodeCVLR(CVLRKindData, 1, 1, 2, 1, make([]byte, CVLRMaxPayload))
	oversized := append(append([]byte(nil), exact...), 0)
	binary.BigEndian.PutUint16(oversized[22:24], CVLRMaxPayload+1)
	send(a, oversized)
	send(a, exact)
	if p := read(b); p.Kind != CVLRKindData || len(p.Payload) != CVLRMaxPayload {
		t.Fatalf("unexpected boundary DATA: kind=%d length=%d", p.Kind, len(p.Payload))
	}
	_ = b.SetReadDeadline(time.Now().Add(80 * time.Millisecond))
	var buf [2048]byte
	if _, err := b.Read(buf[:]); err == nil {
		t.Fatal("oversized datagram produced an extra delivery")
	} else if nerr, ok := err.(net.Error); !ok || !nerr.Timeout() {
		t.Fatal(err)
	}
	forwarded, dropped, _ := s.Stats()
	if forwarded != 1 || dropped != 1 {
		t.Fatalf("forwarded=%d dropped=%d", forwarded, dropped)
	}
}

func TestSTUNServerIPv4Wildcard(t *testing.T) {
	s, err := StartSTUN("0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if !s.Addr().IP.Equal(net.IPv4zero) {
		t.Fatalf("unexpected listen address: %v", s.Addr())
	}
	dest := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: s.Addr().Port}
	c, err := net.DialUDP("udp4", nil, dest)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var txn [12]byte
	request := newSTUNRequest(&txn)
	for _, packet := range [][]byte{append(append([]byte(nil), request...), 0), request} {
		if _, err := c.Write(packet); err != nil {
			t.Fatal(err)
		}
	}
	_ = c.SetReadDeadline(time.Now().Add(time.Second))
	buf := make([]byte, 128)
	n, err := c.Read(buf)
	if err != nil {
		t.Fatal(err)
	}
	mapped, err := parseSTUNResponse(buf[:n], txn)
	if err != nil || mapped.String() != c.LocalAddr().String() {
		t.Fatalf("mapped=%v, local=%v, err=%v", mapped, c.LocalAddr(), err)
	}
	_ = c.SetReadDeadline(time.Now().Add(80 * time.Millisecond))
	if _, err := c.Read(buf); err == nil {
		t.Fatal("malformed request produced an extra response")
	} else if nerr, ok := err.(net.Error); !ok || !nerr.Timeout() {
		t.Fatal(err)
	}
}
