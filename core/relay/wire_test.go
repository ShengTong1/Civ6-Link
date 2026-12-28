package relay

import (
	"bytes"
	"errors"
	"testing"
)

func TestWire(t *testing.T) {
	key := Credential{42}
	p := Packet{Data, 4, 0x1020304, 5, 0x102030405060708, []byte{1, 2, 3}}
	raw, err := Encode(p, key)
	if err != nil {
		t.Fatal(err)
	}
	header := []byte{'C', 'V', 'L', '2', 2, 11, 4, 0, 1, 2, 3, 4, 0, 0, 0, 5, 1, 2, 3, 4, 5, 6, 7, 8, 0, 3, 0, 0}
	if !bytes.Equal(raw[:HeaderSize], header) || len(raw) != HeaderSize+3+TagSize {
		t.Fatal("wire header differs")
	}
	got, err := Decode(raw, key)
	if err != nil || got.Seq != p.Seq || !bytes.Equal(got.Payload, p.Payload) {
		t.Fatalf("wire round trip: %v", err)
	}
	for _, mutate := range []struct {
		index int
		value byte
		want  error
	}{
		{4, 3, ErrVersion}, {5, 13, ErrWire}, {6, 255, ErrWire}, {7, 1, ErrWire},
		{11, 5, ErrAuthentication}, {24, 1, ErrWire}, {27, 1, ErrWire},
		{HeaderSize, 4, ErrAuthentication}, {len(raw) - 1, raw[len(raw)-1] ^ 1, ErrAuthentication},
	} {
		bad := append([]byte(nil), raw...)
		bad[mutate.index] = mutate.value
		if _, err := Decode(bad, key); !errors.Is(err, mutate.want) {
			t.Fatalf("byte %d: got %v, want %v", mutate.index, err, mutate.want)
		}
	}
	for _, bad := range [][]byte{raw[:len(raw)-1], append(append([]byte(nil), raw...), 0)} {
		if _, err := Decode(bad, key); !errors.Is(err, ErrWire) {
			t.Fatal("invalid length accepted")
		}
	}
	if _, err := Decode(raw, Credential{99}); !errors.Is(err, ErrAuthentication) {
		t.Fatal("wrong credential accepted")
	}
	p.Payload = make([]byte, MaxDatagram-HeaderSize-TagSize+1)
	if _, err := Encode(p, key); !errors.Is(err, ErrWire) {
		t.Fatal("oversize accepted")
	}
}

func TestReplayWindow(t *testing.T) {
	var r replay
	for _, step := range []struct {
		seq      uint64
		accepted bool
	}{
		{0, false}, {300, true}, {299, true}, {45, true}, {44, false}, {299, false}, {300, false},
		{301, true}, {45, false}, {46, true}, {1 << 63, true}, {1<<63 - 255, true}, {1<<63 - 256, false},
		{^uint64(0), true}, {^uint64(0), false},
	} {
		if r.accept(step.seq) != step.accepted {
			t.Errorf("sequence %d: expected accepted=%t", step.seq, step.accepted)
		}
	}
}
