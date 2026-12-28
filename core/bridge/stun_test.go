package bridge

import (
	"bytes"
	"net"
	"testing"
	"time"
)

func TestSTUNCodecIPv4AndIPv6(t *testing.T) {
	for _, ip := range []net.IP{net.IPv4(203, 0, 113, 7), net.ParseIP("2001:db8::1234")} {
		var txn [12]byte
		req := newSTUNRequest(&txn)
		if !isSTUNMessage(req) || len(req) != 20 {
			t.Fatal("bad request")
		}
		want := &net.UDPAddr{IP: ip, Port: 54321}
		resp := buildSTUNSuccess(txn[:], want)
		got, err := parseSTUNResponse(resp, txn)
		if err != nil {
			t.Fatalf("parseSTUNResponse: %v", err)
		}
		if got.Port != want.Port || !got.IP.Equal(want.IP) {
			t.Fatalf("mapped addr mismatch: got %v want %v", got, want)
		}
		// Wrong transaction ID must fail.
		var other [12]byte
		_ = newSTUNRequest(&other)
		if _, err := parseSTUNResponse(resp, other); err == nil {
			t.Fatal("wrong transaction ID accepted")
		}
		// Tampered address attribute -> wrong decoded port (integrity expectation via mismatch).
		tampered := append([]byte(nil), resp...)
		tampered[26] ^= 0x01
		if decoded, err := parseSTUNResponse(tampered, txn); err == nil && decoded.Port == want.Port {
			t.Fatal("tampered port went undetected")
		}
	}
}

func TestLocalSTUNServerOverUDP(t *testing.T) {
	srv, err := StartLocalSTUN("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var txn [12]byte
	req := newSTUNRequest(&txn)
	if _, err := c.WriteToUDP(req, srv.Addr()); err != nil {
		t.Fatal(err)
	}
	_ = c.SetReadDeadline(time.Now().Add(time.Second))
	buf := make([]byte, 512)
	n, _, err := c.ReadFromUDP(buf)
	if err != nil {
		t.Fatalf("STUN response timeout: %v", err)
	}
	mapped, err := parseSTUNResponse(buf[:n], txn)
	if err != nil {
		t.Fatal(err)
	}
	if mapped.String() != c.LocalAddr().String() {
		t.Fatalf("reflexive %v != local %v", mapped, c.LocalAddr())
	}
}

func TestPunchHMACAndCandidateCodec(t *testing.T) {
	key := roomAuthKey(123456, 77)
	probe := buildPunch(punchProbe, 77, 10, 1, 999, key)
	p, err := parsePunch(probe, 77, key)
	if err != nil || p.typ != punchProbe || p.src != 10 || p.dst != 1 || p.nonce != 999 {
		t.Fatalf("punch roundtrip failed: %+v %v", p, err)
	}
	wrongKey := roomAuthKey(654321, 77)
	if _, err := parsePunch(probe, 77, wrongKey); err == nil {
		t.Fatal("probe accepted with wrong room token")
	}
	if _, err := parsePunch(probe, 78, key); err == nil {
		t.Fatal("probe accepted with wrong room ID")
	}
	tampered := append([]byte(nil), probe...)
	tampered[20] ^= 0x80 // flip nonce bit without updating HMAC
	if _, err := parsePunch(tampered, 77, key); err == nil {
		t.Fatal("tampered nonce accepted")
	}
	if _, err := parsePunch(probe[:35], 77, key); err == nil {
		t.Fatal("truncated punch frame accepted")
	}

	addrs := []*net.UDPAddr{
		{IP: net.IPv4(192, 0, 2, 1), Port: 5000},
		{IP: net.IPv4(192, 0, 2, 1), Port: 5000}, // duplicate
		{IP: net.IPv4(198, 51, 100, 2), Port: 6000},
		nil,
	}
	dec := decodeCandidates(encodeCandidates(addrs))
	if len(dec) != 2 || dec[0].String() != "192.0.2.1:5000" || dec[1].Port != 6000 {
		t.Fatalf("candidate codec mismatch: %v", dec)
	}
	if len(encodeCandidates(nil)) != 0 || !bytes.Equal(encodeCandidates(nil), []byte{}) {
		t.Fatal("nil candidates should encode empty")
	}
}
