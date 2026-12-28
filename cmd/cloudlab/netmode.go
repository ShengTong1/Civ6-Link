package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	cloudrelay "civlink/core/relay"
)

// loopbackInvitePlaceholder is a public-shaped endpoint embedded in CLB3
// invitations during a loopback self-test, because CLB3 only accepts public
// relay endpoints. The guest replaces it with the real -relay value.
const loopbackInvitePlaceholder = "relay.cloudlab.example:34800"

// hostOptions configures -mode host.
type hostOptions struct {
	Relay         string
	AdminFile     string
	InviteOut     string
	Duration      time.Duration
	Samples       int
	Interval      time.Duration
	PayloadSize   int
	Channel       int
	JSON          bool
	AllowLoopback bool
	Stdout        io.Writer
	Stderr        io.Writer
}

// guestOptions configures -mode guest.
type guestOptions struct {
	Relay         string
	Invite        string
	Duration      time.Duration
	Samples       int
	Interval      time.Duration
	PayloadSize   int
	Channel       int
	JSON          bool
	AllowLoopback bool
	Stdout        io.Writer
	Stderr        io.Writer
}

// summary holds per-direction sample statistics.
type summary struct {
	Mode        string  `json:"mode"`
	Relay       string  `json:"relay"`
	Channel     int     `json:"channel"`
	PayloadSize int     `json:"payload_size"`
	Sent        int     `json:"sent"`
	Received    int     `json:"received"`
	Lost        int     `json:"lost"`
	LossPct     float64 `json:"loss_pct"`
	Bytes       int64   `json:"bytes"`
	Packets     int64   `json:"packets"`
	RTTCount    int     `json:"rtt_count"`
	RTTP50Ms    float64 `json:"rtt_p50_ms"`
	RTTP95Ms    float64 `json:"rtt_p95_ms"`
	RTTMaxMs    float64 `json:"rtt_max_ms"`
	ElapsedMs   int64   `json:"elapsed_ms"`
}

func (s summary) line() string {
	return fmt.Sprintf(
		"SUMMARY mode=%s relay=%s channel=%d payload=%d sent=%d received=%d lost=%d loss=%.2f%% bytes=%d packets=%d rtt_n=%d p50=%.3fms p95=%.3fms max=%.3fms elapsed=%dms",
		s.Mode, s.Relay, s.Channel, s.PayloadSize, s.Sent, s.Received, s.Lost, s.LossPct,
		s.Bytes, s.Packets, s.RTTCount, s.RTTP50Ms, s.RTTP95Ms, s.RTTMaxMs, s.ElapsedMs)
}

func percentile(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	if p <= 0 {
		return sorted[0]
	}
	if p >= 100 {
		return sorted[len(sorted)-1]
	}
	idx := int(float64(len(sorted)-1) * p / 100.0)
	return sorted[idx]
}

func buildSummary(mode, relay string, channel, payloadSize int, sent, received int, rtts []float64, bytes int64, packets int64, elapsed time.Duration) summary {
	sort.Float64s(rtts)
	s := summary{
		Mode: mode, Relay: relay, Channel: channel, PayloadSize: payloadSize,
		Sent: sent, Received: received, Bytes: bytes, Packets: packets,
		ElapsedMs: elapsed.Milliseconds(),
	}
	s.Lost = sent - received
	if s.Lost < 0 {
		s.Lost = 0
	}
	if sent > 0 {
		s.LossPct = float64(s.Lost) / float64(sent) * 100
	}
	s.RTTCount = len(rtts)
	if len(rtts) > 0 {
		s.RTTP50Ms = percentile(rtts, 50)
		s.RTTP95Ms = percentile(rtts, 95)
		s.RTTMaxMs = rtts[len(rtts)-1]
	}
	return s
}

func emitSummary(w io.Writer, s summary, asJSON bool) {
	if asJSON {
		b, _ := json.Marshal(s)
		fmt.Fprintln(w, string(b))
		return
	}
	fmt.Fprintln(w, s.line())
}

// readAdminCredential reads a 32-byte hex credential from a local file. The
// contents are never printed. Only local/test paths are accepted.
func readAdminCredential(path string) (cloudrelay.Credential, error) {
	if path == "" {
		return cloudrelay.Credential{}, errors.New("host mode requires -admin-credential-file")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return cloudrelay.Credential{}, fmt.Errorf("read admin credential file: %w", err)
	}
	text := strings.TrimSpace(string(raw))
	key, err := cloudrelay.ParseCredential(text)
	if err != nil {
		return cloudrelay.Credential{}, errors.New("admin credential file must contain a nonzero 32-byte hex credential")
	}
	return key, nil
}

// validateRelay enforces that a relay endpoint was supplied explicitly.
func validateRelay(relay string) error {
	if strings.TrimSpace(relay) == "" {
		return errors.New("-relay host:port is required (no default cloud host is used)")
	}
	return nil
}

func validatePayloadChannel(payloadSize, channel int) error {
	if payloadSize < 1 || payloadSize > 4116 {
		return fmt.Errorf("-payload-size must be 1..4116, got %d", payloadSize)
	}
	if channel < 0 || channel > 4 {
		return fmt.Errorf("-channel must be 0..4, got %d", channel)
	}
	return nil
}

// samplePayload builds a deterministic payload tagged with a sequence number
// so the receiver can verify ordering and content.
func samplePayload(size int, seq uint32) []byte {
	data := make([]byte, size)
	for i := range data {
		data[i] = byte(i*17+int(seq)) ^ byte(seq>>8)
	}
	if size >= 4 {
		data[0] = byte(seq >> 24)
		data[1] = byte(seq >> 16)
		data[2] = byte(seq >> 8)
		data[3] = byte(seq)
	}
	return data
}

func runHost(ctx context.Context, opt hostOptions) int {
	if opt.Stdout == nil {
		opt.Stdout = os.Stdout
	}
	if opt.Stderr == nil {
		opt.Stderr = os.Stderr
	}
	if err := validateRelay(opt.Relay); err != nil {
		fmt.Fprintf(opt.Stderr, "cloudlab: %v\n", err)
		return 2
	}
	if err := validatePayloadChannel(opt.PayloadSize, opt.Channel); err != nil {
		fmt.Fprintf(opt.Stderr, "cloudlab: %v\n", err)
		return 2
	}
	admin, err := readAdminCredential(opt.AdminFile)
	if err != nil {
		fmt.Fprintf(opt.Stderr, "cloudlab: %v\n", err)
		return 2
	}

	client, err := cloudrelay.Dial(ctx, cloudrelay.ClientConfig{Endpoint: opt.Relay, Admin: admin})
	if err != nil {
		fmt.Fprintf(opt.Stderr, "cloudlab: dial relay: %v\n", err)
		return 1
	}
	defer client.Close()

	room, err := client.CreateRoom(ctx)
	if err != nil {
		fmt.Fprintf(opt.Stderr, "cloudlab: CreateRoom: %v\n", err)
		return 1
	}
	// CLB3 invitations may only carry a public relay endpoint. For a loopback
	// self-test the real endpoint is not public, so we encode a placeholder
	// public endpoint into the CLB3 and the guest overrides it with -relay.
	inviteEndpoint := opt.Relay
	if opt.AllowLoopback {
		inviteEndpoint = loopbackInvitePlaceholder
	}
	invite := room.Invitation("cloudlab", inviteEndpoint)
	code, err := cloudrelay.EncodeInvite(invite)
	if err != nil {
		fmt.Fprintf(opt.Stderr, "cloudlab: EncodeInvite: %v\n", err)
		return 1
	}
	if opt.AllowLoopback {
		fmt.Fprintf(opt.Stdout, "note: -allow-loopback set; CLB3 carries placeholder endpoint %q, guests must pass -relay %s\n",
			loopbackInvitePlaceholder, opt.Relay)
	}
	fmt.Fprintf(opt.Stdout, "HOST room ready: relay=%s channel=%d payload=%d\n", opt.Relay, opt.Channel, opt.PayloadSize)
	fmt.Fprintf(opt.Stdout, "INVITE (test invitation, share over a trusted channel):\n%s\n", code)
	if opt.InviteOut != "" {
		if err := os.WriteFile(opt.InviteOut, []byte(code+"\n"), 0o600); err != nil {
			fmt.Fprintf(opt.Stderr, "cloudlab: write invite file: %v\n", err)
			return 1
		}
		fmt.Fprintf(opt.Stdout, "invite written to %s\n", opt.InviteOut)
	}

	start := time.Now()
	deadline := start.Add(opt.Duration)

	// Host is the responder: it echoes every received sample back to its
	// sender so the guest can measure RTT. It also sends its own numbered
	// samples to each guest that has been seen, so both directions carry load.
	var mu sync.Mutex
	rtts := []float64{}
	received := 0
	sent := 0
	var bytesIn, pktsIn int64
	seen := map[uint32]bool{}

	// Responder goroutine.
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			recvCtx, cancel := context.WithDeadline(ctx, deadline)
			msg, err := client.RecvICV6(recvCtx)
			cancel()
			if err != nil {
				return
			}
			mu.Lock()
			received++
			bytesIn += int64(len(msg.Payload))
			pktsIn++
			seen[msg.SrcPeer] = true
			mu.Unlock()
			// Echo back so the guest can compute RTT.
			_ = client.SendICV6(msg.SrcPeer, byte(opt.Channel), msg.Payload)
		}
	}()

	// Sender loop: send numbered samples to every known guest.
	ticker := time.NewTicker(opt.Interval)
	defer ticker.Stop()
	seq := uint32(0)
sendLoop:
	for {
		select {
		case <-ctx.Done():
			break sendLoop
		case <-ticker.C:
			if !time.Now().Before(deadline) {
				break sendLoop
			}
			mu.Lock()
			targets := make([]uint32, 0, len(seen))
			for id := range seen {
				targets = append(targets, id)
			}
			mu.Unlock()
			for _, dst := range targets {
				seq++
				p := samplePayload(opt.PayloadSize, seq)
				if err := client.SendICV6(dst, byte(opt.Channel), p); err == nil {
					mu.Lock()
					sent++
					mu.Unlock()
				}
			}
			if opt.Samples > 0 && int(seq) >= opt.Samples*max(1, len(seen)) {
				break sendLoop
			}
		}
	}

	// Wait for any remaining echoes briefly, then summarize.
	mu.Lock()
	rcv := received
	snt := sent
	bytesTotal := bytesIn
	pktsTotal := pktsIn
	mu.Unlock()
	wg.Wait()

	s := buildSummary("host", opt.Relay, opt.Channel, opt.PayloadSize, snt, rcv, rtts, bytesTotal, pktsTotal, time.Since(start))
	emitSummary(opt.Stdout, s, opt.JSON)
	return 0
}

func runGuest(ctx context.Context, opt guestOptions) int {
	if opt.Stdout == nil {
		opt.Stdout = os.Stdout
	}
	if opt.Stderr == nil {
		opt.Stderr = os.Stderr
	}
	if err := validateRelay(opt.Relay); err != nil {
		fmt.Fprintf(opt.Stderr, "cloudlab: %v\n", err)
		return 2
	}
	if strings.TrimSpace(opt.Invite) == "" {
		fmt.Fprintln(opt.Stderr, "cloudlab: guest mode requires -invite <CLB3>")
		return 2
	}
	if err := validatePayloadChannel(opt.PayloadSize, opt.Channel); err != nil {
		fmt.Fprintf(opt.Stderr, "cloudlab: %v\n", err)
		return 2
	}
	inv, err := cloudrelay.DecodeInvite(opt.Invite)
	if err != nil {
		fmt.Fprintf(opt.Stderr, "cloudlab: decode invite: %v\n", err)
		return 2
	}
	// In normal use the CLB3 endpoint must match -relay. With -allow-loopback
	// the CLB3 carries a placeholder public endpoint; we override it with the
	// real -relay so the guest joins the loopback relay.
	if inv.RelayEndpoint != opt.Relay {
		if !opt.AllowLoopback {
			fmt.Fprintf(opt.Stderr, "cloudlab: invite relay %q does not match -relay %q (use -allow-loopback for a loopback self-test)\n", inv.RelayEndpoint, opt.Relay)
			return 2
		}
		inv.RelayEndpoint = opt.Relay
	}

	// Dial without ClientConfig.Invite so the client accepts a private/loopback
	// endpoint; JoinRoom still validates the invitation contents.
	client, err := cloudrelay.Dial(ctx, cloudrelay.ClientConfig{Endpoint: opt.Relay})
	if err != nil {
		fmt.Fprintf(opt.Stderr, "cloudlab: dial relay: %v\n", err)
		return 1
	}
	defer client.Close()

	state, err := client.JoinRoom(ctx, inv)
	if err != nil {
		fmt.Fprintf(opt.Stderr, "cloudlab: JoinRoom: %v\n", err)
		return 1
	}
	fmt.Fprintf(opt.Stdout, "GUEST joined: relay=%s peer=%d host=%d channel=%d payload=%d\n",
		opt.Relay, state.PeerID, state.HostPeerID, opt.Channel, opt.PayloadSize)

	start := time.Now()
	deadline := start.Add(opt.Duration)

	var mu sync.Mutex
	rtts := []float64{}
	received := 0
	sent := 0
	var bytesIn, pktsIn int64

	// Responder: echo host samples back so the host could measure RTT and
	// count them as received.
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			recvCtx, cancel := context.WithDeadline(ctx, deadline)
			msg, err := client.RecvICV6(recvCtx)
			cancel()
			if err != nil {
				return
			}
			mu.Lock()
			received++
			bytesIn += int64(len(msg.Payload))
			pktsIn++
			mu.Unlock()
			_ = client.SendICV6(state.HostPeerID, byte(opt.Channel), msg.Payload)
		}
	}()

	// Sender: numbered samples to the host; measure RTT on the echo.
	ticker := time.NewTicker(opt.Interval)
	defer ticker.Stop()
	seq := uint32(0)
sendLoop:
	for {
		select {
		case <-ctx.Done():
			break sendLoop
		case <-ticker.C:
			if !time.Now().Before(deadline) {
				break sendLoop
			}
			seq++
			p := samplePayload(opt.PayloadSize, seq)
			t0 := time.Now()
			if err := client.SendICV6(state.HostPeerID, byte(opt.Channel), p); err == nil {
				mu.Lock()
				sent++
				mu.Unlock()
				// Read the echo (best effort, short deadline) to measure RTT.
				echoCtx, cancel := context.WithTimeout(ctx, opt.Interval+200*time.Millisecond)
				if msg, err := client.RecvICV6(echoCtx); err == nil {
					if len(msg.Payload) >= 4 && bytes.Equal(msg.Payload, p) {
						mu.Lock()
						rtts = append(rtts, float64(time.Since(t0).Microseconds())/1000.0)
						mu.Unlock()
					}
				}
				cancel()
			}
			if opt.Samples > 0 && int(seq) >= opt.Samples {
				break sendLoop
			}
		}
	}

	mu.Lock()
	rcv := received
	snt := sent
	rttCopy := append([]float64(nil), rtts...)
	bytesTotal := bytesIn
	pktsTotal := pktsIn
	mu.Unlock()
	wg.Wait()

	s := buildSummary("guest", opt.Relay, opt.Channel, opt.PayloadSize, snt, rcv, rttCopy, bytesTotal, pktsTotal, time.Since(start))
	emitSummary(opt.Stdout, s, opt.JSON)
	return 0
}
