package main

import (
	"bytes"
	"context"
	"testing"
	"time"

	"civlink/core/bridge"
	cloudrelay "civlink/core/relay"
)

// TestLocalSmoke runs the loopback simulation at a small scale to keep
// `go test ./cmd/cloudlab` fast (no -rounds 3, only 2 guests).
func TestLocalSmoke(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping loopback smoke in -short mode")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var out bytes.Buffer
	code := runLocal(ctx, localOptions{
		Guests: 2, Rounds: 1, Verbose: false,
		Stdout: &out, Stderr: &out,
	})
	if code != 0 {
		t.Fatalf("runLocal exit=%d\n%s", code, out.String())
	}
	if !bytes.Contains(out.Bytes(), []byte("CLOUDLAB ALL PASS")) {
		t.Fatalf("missing ALL PASS marker:\n%s", out.String())
	}
}

// TestPayloadRoundTripFragmentation checks the sample payload helper and the
// fragment boundaries used by the data-plane assertions.
func TestPayloadBoundaries(t *testing.T) {
	for _, size := range []int{1, 1135, 1136, 1137, 1200, 4096, 4116} {
		p := payload(size, byte(size))
		if len(p) != size {
			t.Fatalf("payload(%d) len=%d", size, len(p))
		}
		frames, err := bridge.FragmentInner(bridge.InnerKindData, 0, 1, 1, p, cloudrelay.FragmentPayload)
		if err != nil {
			t.Fatalf("fragment %d: %v", size, err)
		}
		if len(frames) == 0 {
			t.Fatalf("fragment %d produced no frames", size)
		}
	}
	if _, err := bridge.FragmentInner(bridge.InnerKindData, 0, 1, 1, make([]byte, bridge.MaxICV6Datagram+1), cloudrelay.FragmentPayload); err == nil {
		t.Fatal("4117-byte payload was not rejected")
	}
}

// TestSummaryStats verifies percentile/loss computation.
func TestSummaryStats(t *testing.T) {
	rtts := []float64{5, 1, 3, 2, 4}
	s := buildSummary("guest", "127.0.0.1:1", 0, 100, 10, 8, rtts, 800, 8, time.Second)
	if s.Lost != 2 || s.LossPct != 20 {
		t.Fatalf("loss: %+v", s)
	}
	if s.RTTP50Ms != 3 || s.RTTMaxMs != 5 || s.RTTCount != 5 {
		t.Fatalf("rtt: %+v", s)
	}
}
