package main

import (
	"bytes"
	"context"
	"testing"
	"time"

	"civlink/core/icv6frame"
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
		frames, err := icv6frame.FragmentInner(icv6frame.InnerKindData, 0, 1, 1, p, cloudrelay.FragmentPayload)
		if err != nil {
			t.Fatalf("fragment %d: %v", size, err)
		}
		if len(frames) == 0 {
			t.Fatalf("fragment %d produced no frames", size)
		}
	}
	if _, err := icv6frame.FragmentInner(icv6frame.InnerKindData, 0, 1, 1, make([]byte, icv6frame.MaxICV6Datagram+1), cloudrelay.FragmentPayload); err == nil {
		t.Fatal("4117-byte payload was not rejected")
	}
}

// TestSummaryStats verifies percentile/loss computation with the seq-matched
// definitions: matched == len(rtts), lost == sent - matched.
func TestSummaryStats(t *testing.T) {
	rtts := []float64{5, 1, 3, 2, 4}
	s := buildSummary("guest", "127.0.0.1:1", 0, 100, 10, 12, 2, rtts, 800, 12, time.Second)
	if s.Matched != 5 || s.Lost != 5 || s.LossPct != 50 {
		t.Fatalf("loss: %+v", s)
	}
	if s.RTTCount != 5 || s.RTTP50Ms != 3 || s.RTTMinMs != 1 || s.RTTMaxMs != 5 {
		t.Fatalf("rtt: %+v", s)
	}
	if s.Dup != 2 || s.Recv != 12 {
		t.Fatalf("dup/recv: %+v", s)
	}
}

// TestSampleProtocol verifies encode/parse round-trip and that the seq-matched
// stats never count a peer request as an echo, and treat stray/duplicate
// echoes as dup (not matched).
func TestSampleProtocol(t *testing.T) {
	p := encodeSample(1136, sampleKindReq, originGuest, 42)
	if len(p) != 1136 {
		t.Fatalf("encodeSample len=%d", len(p))
	}
	kind, origin, seq, ok := parseSample(p)
	if !ok || kind != sampleKindReq || origin != originGuest || seq != 42 {
		t.Fatalf("parseSample = %v %d %d %v", kind, origin, seq, ok)
	}
	if _, _, _, ok := parseSample([]byte("short")); ok {
		t.Fatal("short datagram parsed as sample")
	}

	st := newSampleStats(originGuest)
	now := time.Now()
	// A request from the host must NOT be counted as our echo.
	st.observe(sampleKindReq, originHost, 1, 1136, now)
	if sent, recv, dup, rtts, _, _ := st.snapshot(); sent != 0 || recv != 1 || dup != 0 || len(rtts) != 0 {
		t.Fatalf("request misclassified: sent=%d recv=%d dup=%d rtts=%d", sent, recv, dup, len(rtts))
	}
	// Our own sent sample, then its echo -> matched.
	st.recordSent(7, now)
	st.observe(sampleKindEcho, originGuest, 7, 1136, now.Add(5*time.Millisecond))
	// Duplicate echo for the same seq -> dup, not matched.
	st.observe(sampleKindEcho, originGuest, 7, 1136, now.Add(6*time.Millisecond))
	// Echo for a seq we never sent -> dup.
	st.observe(sampleKindEcho, originGuest, 99, 1136, now.Add(7*time.Millisecond))
	sent, recv, dup, rtts, _, _ := st.snapshot()
	if sent != 1 || len(rtts) != 1 || dup != 2 {
		t.Fatalf("match/dup: sent=%d rtts=%d dup=%d recv=%d", sent, len(rtts), dup, recv)
	}
	if rtts[0] < 4 || rtts[0] > 50 {
		t.Fatalf("rtt out of range: %v", rtts[0])
	}
}

// runLoopbackSession drives one in-process host + one in-process guest over a
// local CVLR v2 relay using the real runHost/runGuest sample protocol, and
// returns the parsed summaries. It is the regression harness for the
// seq-matched measurement: no responder contention, no loss on loopback.
func runLoopbackSession(t *testing.T, samples, payloadSize int) (host, guest summary) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	closer, endpoint, err := startLocalRelay()
	if err != nil {
		t.Fatalf("startLocalRelay: %v", err)
	}
	defer closer.Close()

	// Admin credential file for the host.
	adminFile := t.TempDir() + "/admin.txt"
	if err := writeCredentialFile(adminFile, testAdminCredential); err != nil {
		t.Fatalf("write admin: %v", err)
	}
	inviteFile := t.TempDir() + "/invite.txt"

	hostOut := &syncBuffer{}
	hostErr := &syncBuffer{}
	hostDone := make(chan int, 1)
	go func() {
		hostDone <- runHost(ctx, hostOptions{
			Relay: endpoint, AdminFile: adminFile, InviteOut: inviteFile,
			Duration: 30 * time.Second, Samples: samples, Interval: 2 * time.Millisecond,
			PayloadSize: payloadSize, Channel: 0, JSON: true, AllowLoopback: true,
			Stdout: hostOut, Stderr: hostErr,
		})
	}()

	// Wait for the invite file to appear.
	var invite string
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		b, err := readFileString(inviteFile)
		if err == nil && len(b) > 0 {
			invite = trimSpace(b)
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if invite == "" {
		t.Fatalf("invite not written; host stderr=%s", hostErr.String())
	}

	guestOut := &syncBuffer{}
	guestErr := &syncBuffer{}
	guestCode := runGuest(ctx, guestOptions{
		Relay: endpoint, Invite: invite,
		Duration: 30 * time.Second, Samples: samples, Interval: 2 * time.Millisecond,
		PayloadSize: payloadSize, Channel: 0, JSON: true, AllowLoopback: true,
		Stdout: guestOut, Stderr: guestErr,
	})
	if guestCode != 0 {
		t.Fatalf("runGuest exit=%d stderr=%s", guestCode, guestErr.String())
	}
	if code := <-hostDone; code != 0 {
		t.Fatalf("runHost exit=%d stderr=%s", code, hostErr.String())
	}

	host = parseSummaryLine(t, hostOut.String())
	guest = parseSummaryLine(t, guestOut.String())
	return host, guest
}

// TestNetModeLoopbackStats is the statistical/race regression test: a host and
// guest exchange 200 samples of 1136 bytes over a local relay, and each side
// must report matched == sent, loss == 0, rtt_count == matched, and a sane p95.
// It is run repeatedly (see -count) to catch flakiness from the old responder
// contention bug.
func TestNetModeLoopbackStats(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping loopback netmode stats in -short mode")
	}
	const samples = 200
	const payloadSize = 1136
	host, guest := runLoopbackSession(t, samples, payloadSize)

	for _, side := range []struct {
		name string
		s    summary
	}{{"host", host}, {"guest", guest}} {
		s := side.s
		if s.Sent != samples {
			t.Fatalf("%s sent=%d want %d (%s)", side.name, s.Sent, samples, s.line())
		}
		if s.Matched != s.Sent {
			t.Fatalf("%s matched=%d sent=%d loss=%d (%s)", side.name, s.Matched, s.Sent, s.Lost, s.line())
		}
		if s.Lost != 0 || s.LossPct != 0 {
			t.Fatalf("%s loss=%d (%.2f%%) (%s)", side.name, s.Lost, s.LossPct, s.line())
		}
		if s.RTTCount != s.Matched {
			t.Fatalf("%s rtt_count=%d matched=%d (%s)", side.name, s.RTTCount, s.Matched, s.line())
		}
		// RTT ordering must be monotonic. On loopback the true RTT can be below
		// the OS clock resolution, so p50 may legitimately read 0; what matters
		// is that percentiles are ordered and the tail is sane.
		if s.RTTP95Ms < s.RTTP50Ms || s.RTTMaxMs < s.RTTP95Ms || s.RTTMinMs < 0 {
			t.Fatalf("%s rtt ordering bad p50=%v p95=%v max=%v (%s)", side.name, s.RTTP50Ms, s.RTTP95Ms, s.RTTMaxMs, s.line())
		}
		// Loopback RTT is small; a p95 above 500ms would signal a stall/race.
		if s.RTTP95Ms > 500 {
			t.Fatalf("%s p95=%.3fms too high for loopback (%s)", side.name, s.RTTP95Ms, s.line())
		}
	}
}
