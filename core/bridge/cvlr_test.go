package bridge

import (
	"bytes"
	"encoding/binary"
	"errors"
	"net"
	"testing"
	"time"
)

func TestCVLRCodecNeverTruncates(t *testing.T) {
	maxPayload := bytes.Repeat([]byte{0x5A}, CVLRMaxPayload)
	b, err := EncodeCVLR(CVLRKindData, 9, 2, 3, 77, maxPayload)
	if err != nil || len(b) != CVLRMaxDatagram {
		t.Fatalf("max CVLR frame failed: len=%d err=%v", len(b), err)
	}
	p, err := DecodeCVLR(b)
	if err != nil || p.Room != 9 || p.Src != 2 || p.Dst != 3 || p.Seq != 77 || !bytes.Equal(p.Payload, maxPayload) {
		t.Fatalf("CVLR roundtrip mismatch: %+v %v", p, err)
	}

	over := bytes.Repeat([]byte{1}, CVLRMaxPayload+1)
	out, err := EncodeCVLR(CVLRKindData, 9, 2, 3, 1, over)
	if !errors.Is(err, ErrCVLROversize) || out != nil {
		t.Fatalf("oversize CVLR payload must error with nil bytes (no truncation), got len=%d err=%v", len(out), err)
	}

	// Reject malformed frames on decode.
	if _, err := DecodeCVLR(b[:23]); err == nil {
		t.Fatal("short header accepted")
	}
	bad := append([]byte(nil), b...)
	bad[0] = 'X'
	if _, err := DecodeCVLR(bad); err == nil {
		t.Fatal("bad magic accepted")
	}
	bad = append([]byte(nil), b...)
	bad[4] = 2
	if _, err := DecodeCVLR(bad); err == nil {
		t.Fatal("bad version accepted")
	}
	bad = append([]byte(nil), b...)
	binary.BigEndian.PutUint16(bad[22:24], CVLRMaxPayload+1)
	if _, err := DecodeCVLR(bad); !errors.Is(err, ErrCVLROversize) {
		t.Fatalf("declared oversize plen not rejected with ErrCVLROversize: %v", err)
	}
	bad = append([]byte(nil), b...)
	binary.BigEndian.PutUint16(bad[22:24], CVLRMaxPayload-1)
	if _, err := DecodeCVLR(bad); err == nil {
		t.Fatal("trailing bytes / length mismatch accepted")
	}
}

func TestCVLRIncomingMatchesRustFilter(t *testing.T) {
	mk := func(kind byte, room, src, dst uint32, payload []byte) []byte {
		b, _ := EncodeCVLR(kind, room, src, dst, 1, payload)
		return b
	}
	if _, ok := CVLRIncoming(mk(CVLRKindData, 7, 2, 3, []byte("x")), 7, 3); !ok {
		t.Fatal("valid DATA rejected")
	}
	for _, tc := range [][3]uint32{{8, 2, 3}, {7, 3, 3}, {7, 0, 3}, {7, 2, 4}} {
		room, src, dst := tc[0], tc[1], tc[2]
		if _, ok := CVLRIncoming(mk(CVLRKindData, room, src, dst, []byte("x")), 7, 3); ok {
			t.Fatalf("DATA accepted with room=%d src=%d dst=%d", room, src, dst)
		}
	}
	if _, ok := CVLRIncoming(mk(CVLRKindRegisterOK, 7, 3, 0, []byte{1}), 7, 3); ok {
		t.Fatal("REGISTER_OK with nonempty payload accepted")
	}
	if _, ok := CVLRIncoming(mk(CVLRKindError, 7, 3, 0, []byte{1, 2}), 7, 3); ok {
		t.Fatal("ERROR with 2-byte payload accepted")
	}
	if _, ok := CVLRIncoming(mk(CVLRKindHeartbeatAck, 7, 3, 0, nil), 7, 3); !ok {
		t.Fatal("valid HEARTBEAT_ACK rejected")
	}
}

func TestRelayServerUnicastBroadcastAndToken(t *testing.T) {
	srv, err := StartRelay("127.0.0.1:0", 424242)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	newClient := func() *net.UDPConn {
		c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		return c
	}
	sendReg := func(c *net.UDPConn, room, id uint32, token uint64) {
		var tok [8]byte
		binary.BigEndian.PutUint64(tok[:], token)
		b, _ := EncodeCVLR(CVLRKindRegister, room, id, 0, 1, tok[:])
		_, _ = c.WriteToUDP(b, srv.LocalAddr())
	}
	readPkt := func(c *net.UDPConn, timeout time.Duration) (CVLRPacket, bool) {
		_ = c.SetReadDeadline(time.Now().Add(timeout))
		buf := make([]byte, 2048)
		n, _, err := c.ReadFromUDP(buf)
		if err != nil {
			return CVLRPacket{}, false
		}
		p, err := DecodeCVLR(buf[:n])
		return p, err == nil
	}

	cA, cB, cC, cBad := newClient(), newClient(), newClient(), newClient()
	cOtherRoom := newClient()
	sendReg(cA, 5, 11, 424242)
	sendReg(cB, 5, 22, 424242)
	sendReg(cC, 5, 33, 424242)
	sendReg(cOtherRoom, 6, 22, 424242) // Same token and peer ID as B.
	for _, c := range []*net.UDPConn{cA, cB, cC, cOtherRoom} {
		p, ok := readPkt(c, time.Second)
		if !ok || p.Kind != CVLRKindRegisterOK {
			t.Fatalf("expected REGISTER_OK, got %+v ok=%v", p, ok)
		}
	}
	// Wrong token rejected and unregistered DATA refused with error code 3.
	sendReg(cBad, 5, 44, 999999)
	if p, ok := readPkt(cBad, time.Second); !ok || p.Kind != CVLRKindError || p.Payload[0] != CVLRErrBadToken {
		t.Fatalf("expected bad token ERROR, got %+v ok=%v", p, ok)
	}
	badData, _ := EncodeCVLR(CVLRKindData, 5, 44, 11, 1, []byte("nope"))
	_, _ = cBad.WriteToUDP(badData, srv.LocalAddr())
	if p, ok := readPkt(cBad, time.Second); !ok || p.Kind != CVLRKindError || p.Payload[0] != CVLRErrUnregAddr {
		t.Fatalf("expected unregistered error, got %+v ok=%v", p, ok)
	}

	// Unicast A(11) -> B(22): only B receives.
	uni, _ := EncodeCVLR(CVLRKindData, 5, 11, 22, 7, []byte("unicast-payload"))
	_, _ = cA.WriteToUDP(uni, srv.LocalAddr())
	pB, ok := readPkt(cB, time.Second)
	if !ok || pB.Kind != CVLRKindData || pB.Src != 11 || pB.Dst != 22 || string(pB.Payload) != "unicast-payload" {
		t.Fatalf("B did not get unicast: %+v", pB)
	}
	if _, ok := readPkt(cA, 60*time.Millisecond); ok {
		t.Fatal("sender A received echo of unicast")
	}
	if _, ok := readPkt(cC, 60*time.Millisecond); ok {
		t.Fatal("C received unicast addressed to B")
	}

	// Broadcast dst=0 from A: B and C get 1 addressed copy each, A gets none.
	bc, _ := EncodeCVLR(CVLRKindData, 5, 11, 0, 8, []byte("room-bcast"))
	_, _ = cA.WriteToUDP(bc, srv.LocalAddr())
	for _, want := range []struct {
		c   *net.UDPConn
		dst uint32
	}{{cB, 22}, {cC, 33}} {
		p, ok := readPkt(want.c, time.Second)
		if !ok || p.Kind != CVLRKindData || p.Src != 11 || p.Dst != want.dst || string(p.Payload) != "room-bcast" {
			t.Fatalf("broadcast peer %d got %+v ok=%v", want.dst, p, ok)
		}
	}
	if _, ok := readPkt(cA, 60*time.Millisecond); ok {
		t.Fatal("broadcast echoed back to sender")
	}
	if _, ok := readPkt(cOtherRoom, 60*time.Millisecond); ok {
		t.Fatal("a room received traffic belonging to a different room")
	}
	for _, c := range []*net.UDPConn{cB, cC} {
		if _, ok := readPkt(c, 60*time.Millisecond); ok {
			t.Fatal("duplicate broadcast copy delivered")
		}
	}
}
