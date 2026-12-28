package relay

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"
)

func TestICRLFrameRoundTrip(t *testing.T) {
	data := bytes.Repeat([]byte{0xAB}, ICRLMaxData)
	cases := []ICRLFrame{
		{Kind: ICRLHello, Generation: 7, Payload: make([]byte, ICRLNonceSize)},
		{Kind: ICRLReady, Generation: 7, Payload: []byte{0, 0, 0, 2, 0, 0, 0, 1}},
		{Kind: ICRLData, Channel: 0, Generation: 9, Peer: 3, Payload: []byte{1}},
		{Kind: ICRLData, Channel: 4, Generation: 9, Peer: 0xFFFFFFFF, Payload: data},
		{Kind: ICRLDisconnected, Generation: 9, Payload: []byte{0, 0, 0, 1}},
		{Kind: ICRLPeerGone, Generation: 9, Payload: []byte{0, 0, 0, 5}},
		{Kind: ICRLError, Generation: 9, Payload: []byte{0, 0, 0, 2}},
	}
	for _, want := range cases {
		raw, err := EncodeICRL(want)
		if err != nil {
			t.Fatalf("encode kind %d: %v", want.Kind, err)
		}
		if len(raw) != ICRLHeaderSize+len(want.Payload) {
			t.Fatalf("kind %d: wrong length %d", want.Kind, len(raw))
		}
		got, err := DecodeICRL(raw)
		if err != nil {
			t.Fatalf("decode kind %d: %v", want.Kind, err)
		}
		if got.Kind != want.Kind || got.Channel != want.Channel || got.Generation != want.Generation || got.Peer != want.Peer {
			t.Fatalf("kind %d: header mismatch %+v", want.Kind, got)
		}
		if !bytes.Equal(got.Payload, want.Payload) {
			t.Fatalf("kind %d: payload mismatch", want.Kind)
		}
	}
}

func TestICRLHeaderLayout(t *testing.T) {
	f := ICRLFrame{Kind: ICRLData, Channel: 2, Generation: 0x0102030405060708, Peer: 0x0A0B0C0D, Payload: []byte{9, 8, 7}}
	raw, err := EncodeICRL(f)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw[:4]) != "ICRL" {
		t.Fatalf("magic: %q", raw[:4])
	}
	if raw[4] != 1 || raw[5] != ICRLData || raw[6] != 2 || raw[7] != 0 {
		t.Fatalf("header bytes: %v", raw[4:8])
	}
	if binary.BigEndian.Uint64(raw[8:16]) != 0x0102030405060708 {
		t.Fatal("generation not big-endian")
	}
	if binary.BigEndian.Uint32(raw[16:20]) != 0x0A0B0C0D {
		t.Fatal("peer not big-endian")
	}
	if binary.BigEndian.Uint16(raw[20:22]) != 3 {
		t.Fatal("length wrong")
	}
	if binary.BigEndian.Uint16(raw[22:24]) != 0 {
		t.Fatal("reserved not zero")
	}
}

func TestICRLRejectsInvalid(t *testing.T) {
	valid, _ := EncodeICRL(ICRLFrame{Kind: ICRLData, Channel: 0, Payload: []byte{1, 2, 3}})
	bad := func(mut func([]byte) []byte) []byte {
		b := append([]byte(nil), valid...)
		return mut(b)
	}
	cases := map[string][]byte{
		"bad magic":     bad(func(b []byte) []byte { b[0] = 'X'; return b }),
		"bad version":   bad(func(b []byte) []byte { b[4] = 2; return b }),
		"bad kind":      bad(func(b []byte) []byte { b[5] = 99; return b }),
		"bad channel":   bad(func(b []byte) []byte { b[6] = 5; return b }),
		"reserved flag": bad(func(b []byte) []byte { b[7] = 1; return b }),
		"reserved word": bad(func(b []byte) []byte { b[22] = 1; return b }),
		"short":         valid[:ICRLHeaderSize-1],
		"truncated":     valid[:len(valid)-1],
		"extra":         append(append([]byte(nil), valid...), 0),
	}
	for name, raw := range cases {
		if _, err := DecodeICRL(raw); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestICRLRejectsBadPayloadLengths(t *testing.T) {
	// Empty Data is invalid.
	if _, err := EncodeICRL(ICRLFrame{Kind: ICRLData, Channel: 0}); err == nil {
		t.Fatal("empty Data accepted")
	}
	// Oversize Data is invalid.
	if _, err := EncodeICRL(ICRLFrame{Kind: ICRLData, Channel: 0, Payload: make([]byte, ICRLMaxData+1)}); err == nil {
		t.Fatal("oversize Data accepted")
	}
	// Hello must be exactly 16 bytes.
	if _, err := EncodeICRL(ICRLFrame{Kind: ICRLHello, Payload: make([]byte, 8)}); err == nil {
		t.Fatal("short Hello accepted")
	}
	// Ready must be 8 bytes.
	if _, err := EncodeICRL(ICRLFrame{Kind: ICRLReady, Payload: make([]byte, 4)}); err == nil {
		t.Fatal("short Ready accepted")
	}
	// PeerGone must be 4 bytes.
	if _, err := EncodeICRL(ICRLFrame{Kind: ICRLPeerGone, Payload: make([]byte, 2)}); err == nil {
		t.Fatal("short PeerGone accepted")
	}
	// Control frames must not use a data channel.
	if _, err := EncodeICRL(ICRLFrame{Kind: ICRLPeerGone, Channel: 1, Payload: make([]byte, 4)}); err == nil {
		t.Fatal("PeerGone on data channel accepted")
	}
}

func TestICRLHeaderLengthValidation(t *testing.T) {
	// A header declaring an oversize Data length must be rejected before the
	// payload is read.
	hdr := make([]byte, ICRLHeaderSize)
	copy(hdr, ICRLMagic)
	hdr[4] = ICRLVersion
	hdr[5] = ICRLData
	binary.BigEndian.PutUint16(hdr[20:22], ICRLMaxData+1)
	if _, err := DecodeICRLHeader(hdr); !errors.Is(err, ErrICRLWire) {
		t.Fatalf("oversize declared length: %v", err)
	}
}

func TestNewSessionParams(t *testing.T) {
	a, err := NewSessionParams(0, 1234)
	if err != nil {
		t.Fatal(err)
	}
	if a.Generation != 1 {
		t.Fatalf("zero generation should become 1, got %d", a.Generation)
	}
	if a.Nonce == ([ICRLNonceSize]byte{}) {
		t.Fatal("nonce is zero")
	}
	if len(a.NonceHex()) != 32 {
		t.Fatalf("nonce hex length %d", len(a.NonceHex()))
	}
	if a.Pipe == "" || a.BrokerPID != 1234 {
		t.Fatalf("params: %+v", a)
	}
	b, err := NewSessionParams(2, 1234)
	if err != nil {
		t.Fatal(err)
	}
	if a.Pipe == b.Pipe || a.Nonce == b.Nonce {
		t.Fatal("session params are not unique")
	}
	if b.Generation != 2 {
		t.Fatalf("generation not preserved: %d", b.Generation)
	}
}
