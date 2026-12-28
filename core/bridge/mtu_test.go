package bridge

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math/rand"
	"testing"
	"time"
)

func TestFragmentLosslessRoundTripAndSizes(t *testing.T) {
	payload := make([]byte, MaxICV6Datagram)
	for i := range payload {
		payload[i] = byte((i * 37) & 0xFF)
	}
	sizes := []int{0, 1, 127, 1200, 1201, 2399, 2400, 2401, 4112, 4116}
	steps := []int{DefaultFragPayload, 128, 1352, 900}
	for _, step := range steps {
		for _, sz := range sizes {
			r := NewReassembler(time.Second)
			frames, err := FragmentInner(InnerKindData, ChannelDisc(2), 0x12345678, 99, payload[:sz], step)
			if err != nil {
				t.Fatalf("step=%d size=%d: %v", step, sz, err)
			}
			for _, f := range frames {
				if len(f) > CVLRMaxPayload {
					t.Fatalf("inner frame %d exceeds CVLRMaxPayload 1376", len(f))
				}
				if _, err := EncodeCVLR(CVLRKindData, 1, 2, 1, 0, f); err != nil {
					t.Fatalf("frame cannot fit CVLR DATA: %v", err)
				}
			}
			// Shuffle + inject duplicates: still exactly one complete delivery.
			order := rand.New(rand.NewSource(int64(sz + step))).Perm(len(frames))
			readyCount := 0
			for k, idx := range order {
				res, err := r.AddAt(time.Unix(100, 0), 7, frames[idx])
				if err != nil {
					t.Fatalf("Add error: %v", err)
				}
				if res.Ready {
					readyCount++
					if res.Channel != ChannelDisc(2) || res.InnerKind != InnerKindData || !bytes.Equal(res.Payload, payload[:sz]) {
						t.Fatalf("roundtrip mismatch step=%d size=%d", step, sz)
					}
				}
				if k%2 == 0 {
					if _, err := r.AddAt(time.Unix(100, 0), 7, frames[idx]); err != nil {
						t.Fatalf("duplicate fragment rejected: %v", err)
					}
				}
			}
			if readyCount != 1 {
				t.Fatalf("expected exactly 1 delivery, got ready=%d (size=%d)", readyCount, sz)
			}
			// Late duplicates of an already-completed msgID may only form an
			// incomplete entry, which expires and never produces a second delivery.
			r.SweepExpired(time.Unix(110, 0))
			if r.Pending() != 0 {
				t.Fatalf("leftover assembly did not expire (size=%d)", sz)
			}
		}
	}
}

func TestFragmentRejectsOversizeWithoutTruncation(t *testing.T) {
	for _, sz := range []int{MaxICV6Datagram + 1, 8192, 65507} {
		frames, err := FragmentInner(InnerKindData, ChannelGame, 1, 1, make([]byte, sz), DefaultFragPayload)
		if !errors.Is(err, ErrPayloadTooLarge) {
			t.Fatalf("size %d: expected ErrPayloadTooLarge, got %v", sz, err)
		}
		if len(frames) != 0 {
			t.Fatalf("oversize payload produced %d fragments (partial truncation!)", len(frames))
		}
	}
	for _, step := range []int{1, 64, CVLRMaxPayload - InnerHdrLen + 1} {
		if _, err := FragmentInner(InnerKindData, ChannelGame, 1, 1, []byte("abc"), step); err == nil {
			t.Fatalf("invalid fragStep %d accepted", step)
		}
	}
}

func TestReassemblerMissingFragmentExpiresWithoutPartialDelivery(t *testing.T) {
	r := NewReassembler(3 * time.Second)
	payload := bytes.Repeat([]byte{0xAB}, 3000) // 3 fragments at 1200B: 1200, 1200, 600
	frames, err := FragmentInner(InnerKindData, ChannelGame, 55, 42, payload, 1200)
	if err != nil || len(frames) != 3 {
		t.Fatalf("fragment: n=%d err=%v", len(frames), err)
	}
	t0 := time.Unix(1000, 0)
	for _, f := range frames[:2] {
		res, err := r.AddAt(t0, 3, f)
		if err != nil || res.Ready || res.Payload != nil {
			t.Fatalf("incomplete assembly leaked data: ready=%v err=%v", res.Ready, err)
		}
	}
	if n := r.SweepExpired(t0.Add(2 * time.Second)); n != 0 || r.ExpiredTotal() != 0 {
		t.Fatalf("expired too early: n=%d", n)
	}
	if n := r.SweepExpired(t0.Add(3100 * time.Millisecond)); n != 1 || r.ExpiredTotal() != 1 || r.Pending() != 0 {
		t.Fatalf("expected 1 expired incomplete message, got %d", n)
	}
}

func TestReassemblerRejectsMalformedAndConflictingFragments(t *testing.T) {
	frames, _ := FragmentInner(InnerKindData, ChannelGame, 1, 10, bytes.Repeat([]byte{1}, 2000), 1200)
	r := NewReassembler(time.Second)
	for _, f := range frames {
		if _, err := r.Add(2, f); err != nil {
			t.Fatal(err)
		}
	}

	mutations := map[string]func(b []byte){
		"short":         func(b []byte) { b = b[:10] },
		"badMagic":      func(b []byte) { b[0] = 'X' },
		"badVersion":    func(b []byte) { b[2] = 9 },
		"flags":         func(b []byte) { b[5] = 1 },
		"badKind":       func(b []byte) { b[3] = 9 },
		"badChannel":    func(b []byte) { b[4] = 9 },
		"fragIdxRange":  func(b []byte) { binary.BigEndian.PutUint16(b[6:8], 99) },
		"fragCntZero":   func(b []byte) { binary.BigEndian.PutUint16(b[8:10], 0) },
		"oversizeTotal": func(b []byte) { binary.BigEndian.PutUint32(b[14:18], MaxICV6Datagram+1) },
		"badStep":       func(b []byte) { binary.BigEndian.PutUint16(b[22:24], 0) },
		"truncatedTail": func(b []byte) { b = b[:len(b)-1] },
	}
	for name, mut := range mutations {
		b := append([]byte(nil), frames[0]...)
		// Apply slice-shortening mutations via wrapper length check:
		if name == "short" || name == "truncatedTail" {
			if _, err := r.Add(2, b[:len(b)-5]); err == nil {
				t.Fatalf("mutation %s accepted", name)
			}
			continue
		}
		mut(b)
		if _, err := r.Add(2, b); err == nil {
			t.Fatalf("mutation %s accepted", name)
		}
	}

	// Conflicting metadata for same message key drops assembly.
	base, _ := FragmentInner(InnerKindData, ChannelGame, 7, 77, bytes.Repeat([]byte{2}, 3000), 1200)
	if _, err := r.Add(5, base[0]); err != nil {
		t.Fatal(err)
	}
	badMeta := append([]byte(nil), base[1]...)
	binary.BigEndian.PutUint32(badMeta[14:18], 2999) // wrong totalLen vs fragStep? adjust step-aware expected: 3000 -> last 600 vs declared 2999
	if _, err := r.Add(5, badMeta); err == nil {
		t.Fatal("inconsistent totalLen accepted")
	}
	// Conflicting duplicate bytes for same index.
	if _, err := r.Add(5, base[0]); err != nil {
		t.Fatal(err)
	}
	// Start a fresh valid assembly on another peer and inject conflicting duplicate payload.
	if _, err := r.Add(6, base[0]); err != nil {
		t.Fatal(err)
	}
	dup := append([]byte(nil), base[0]...)
	dup[InnerHdrLen+10] ^= 0xFF
	if _, err := r.Add(6, dup); !errors.Is(err, ErrFragmentConflict) {
		t.Fatalf("expected ErrFragmentConflict, got %v", err)
	}
	if len(frames) != 2 {
		t.Fatalf("expected 2 fragments for 2000B at 1200B, got %d", len(frames))
	}
}
