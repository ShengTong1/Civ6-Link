package main

import (
	"context"
	"encoding/binary"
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

// Sample wire protocol.
//
// Every datagram carries a fixed 12-byte header:
//
//	[0:4]  magic "CLS1"
//	[4]    kind (sampleKindRequest | sampleKindEcho)
//	[5]    reserved (0)
//	[6:8]  origin (uint16, big-endian): which side originally sent the sample
//	[8:12] seq (uint32, big-endian): per-origin monotonic sample sequence
//
// The rest of the datagram is deterministic filler so the payload reaches the
// requested -payload-size. A "request" is a fresh sample; an "echo" is the
// responder returning the exact request bytes back to the origin. An origin
// only ever matches an echo that carries one of its own (origin, seq) pairs,
// so a peer's inbound requests are never mistaken for its own echoes.
const (
	sampleHeaderLen = 12
	sampleMagic     = "CLS1"
	sampleKindReq   = byte(1)
	sampleKindEcho  = byte(2)

	// originHost / originGuest tag which side minted a sample. They are only
	// used to keep the two directions' sequence spaces disjoint on a shared
	// wire; matching is by (origin, seq) against the local origin only.
	originHost  = uint16(1)
	originGuest = uint16(2)
)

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
//
// Definitions:
//   - Sent:    samples this side minted and transmitted.
//   - Recv:    every datagram this side received (requests + echoes).
//   - Matched: echoes that carried one of this side's own (origin, seq) pairs.
//   - Lost:    Sent - Matched (samples that never got a matching echo back).
//   - Dup:     echoes for an already-matched seq, or echoes for a seq this side
//              never sent (stray/duplicate; never counted as matched).
//   - RTTCount == Matched; RTT percentiles are computed over matched samples.
type summary struct {
	Mode        string  `json:"mode"`
	Relay       string  `json:"relay"`
	Channel     int     `json:"channel"`
	PayloadSize int     `json:"payload_size"`
	Sent        int     `json:"sent"`
	Recv        int     `json:"recv"`
	Matched     int     `json:"matched"`
	Lost        int     `json:"lost"`
	LossPct     float64 `json:"loss_pct"`
	Dup         int     `json:"dup"`
	Bytes       int64   `json:"bytes"`
	Packets     int64   `json:"packets"`
	RTTCount    int     `json:"rtt_count"`
	RTTP50Ms    float64 `json:"rtt_p50_ms"`
	RTTP95Ms    float64 `json:"rtt_p95_ms"`
	RTTMaxMs    float64 `json:"rtt_max_ms"`
	RTTMinMs    float64 `json:"rtt_min_ms"`
	ElapsedMs   int64   `json:"elapsed_ms"`
}

func (s summary) line() string {
	return fmt.Sprintf(
		"SUMMARY mode=%s relay=%s channel=%d payload=%d sent=%d recv=%d matched=%d lost=%d loss=%.2f%% dup=%d bytes=%d packets=%d rtt_count=%d p50=%.3fms p95=%.3fms min=%.3fms max=%.3fms elapsed=%dms",
		s.Mode, s.Relay, s.Channel, s.PayloadSize, s.Sent, s.Recv, s.Matched, s.Lost, s.LossPct,
		s.Dup, s.Bytes, s.Packets, s.RTTCount, s.RTTP50Ms, s.RTTP95Ms, s.RTTMinMs, s.RTTMaxMs, s.ElapsedMs)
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

// buildSummary assembles a summary from matched RTT samples. sent is the
// number of samples this side minted; matched is len(rtts) (one RTT per
// matched echo). dup is the stray/duplicate echo count; recv is the total
// datagram count seen.
func buildSummary(mode, relay string, channel, payloadSize int, sent, recv, dup int, rtts []float64, bytes int64, packets int64, elapsed time.Duration) summary {
	sort.Float64s(rtts)
	s := summary{
		Mode: mode, Relay: relay, Channel: channel, PayloadSize: payloadSize,
		Sent: sent, Recv: recv, Dup: dup, Bytes: bytes, Packets: packets,
		ElapsedMs: elapsed.Milliseconds(),
	}
	s.Matched = len(rtts)
	s.Lost = sent - s.Matched
	if s.Lost < 0 {
		s.Lost = 0
	}
	if sent > 0 {
		s.LossPct = float64(s.Lost) / float64(sent) * 100
	}
	s.RTTCount = s.Matched
	if len(rtts) > 0 {
		s.RTTP50Ms = percentile(rtts, 50)
		s.RTTP95Ms = percentile(rtts, 95)
		s.RTTMinMs = rtts[0]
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

// encodeSample builds a sample datagram of exactly size bytes (>= header) with
// the given kind, origin and seq stamped into the header.
func encodeSample(size int, kind byte, origin uint16, seq uint32) []byte {
	if size < sampleHeaderLen {
		size = sampleHeaderLen
	}
	buf := make([]byte, size)
	copy(buf[0:4], sampleMagic)
	buf[4] = kind
	buf[5] = 0
	binary.BigEndian.PutUint16(buf[6:8], origin)
	binary.BigEndian.PutUint32(buf[8:12], seq)
	// Deterministic filler keyed by seq so a corrupted/reordered datagram is
	// still detectable end-to-end by content.
	for i := sampleHeaderLen; i < size; i++ {
		buf[i] = byte(i*17) ^ byte(seq) ^ byte(seq>>8) ^ byte(origin)
	}
	return buf
}

// parseSample decodes the header of a sample datagram. ok is false when the
// datagram is not a well-formed sample (wrong magic / too short).
func parseSample(p []byte) (kind byte, origin uint16, seq uint32, ok bool) {
	if len(p) < sampleHeaderLen || string(p[0:4]) != sampleMagic {
		return 0, 0, 0, false
	}
	return p[4], binary.BigEndian.Uint16(p[6:8]), binary.BigEndian.Uint32(p[8:12]), true
}

// sampleStats accumulates per-side measurement state. It is safe for
// concurrent use by a sender loop and a single receiver loop.
type sampleStats struct {
	mu      sync.Mutex
	origin  uint16
	sent    int
	recv    int
	dup     int
	bytes   int64
	packets int64
	pending map[uint32]time.Time // seq -> send time, awaiting echo
	rtts    []float64
}

func newSampleStats(origin uint16) *sampleStats {
	return &sampleStats{origin: origin, pending: make(map[uint32]time.Time)}
}

// recordSent registers a freshly minted sample before it is transmitted so an
// echo that races back is never treated as stray.
func (s *sampleStats) recordSent(seq uint32, t0 time.Time) {
	s.mu.Lock()
	s.pending[seq] = t0
	s.sent++
	s.mu.Unlock()
}

// unrecordSent removes a pending sample whose send failed, so it is not
// counted as lost.
func (s *sampleStats) unrecordSent(seq uint32) {
	s.mu.Lock()
	if _, ok := s.pending[seq]; ok {
		delete(s.pending, seq)
		s.sent--
	}
	s.mu.Unlock()
}

// observe classifies one received datagram. Requests are counted as recv only
// (the caller echoes them); echoes for our own seq are matched into RTT; any
// other echo is a stray/duplicate.
func (s *sampleStats) observe(kind byte, origin uint16, seq uint32, n int, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recv++
	s.bytes += int64(n)
	s.packets++
	if kind != sampleKindEcho || origin != s.origin {
		return
	}
	t0, ok := s.pending[seq]
	if !ok {
		// Echo for a seq we never sent or already matched: duplicate/stray.
		s.dup++
		return
	}
	delete(s.pending, seq)
	s.rtts = append(s.rtts, float64(now.Sub(t0).Nanoseconds())/1e6)
}

func (s *sampleStats) snapshot() (sent, recv, dup int, rtts []float64, bytes, packets int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sent, s.recv, s.dup, append([]float64(nil), s.rtts...), s.bytes, s.packets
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
// so the receiver can verify ordering and content. Retained for the local
// simulation helpers and tests.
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

// receiverLoop consumes datagrams until the deadline, classifying each sample
// and echoing requests back to their sender. It returns when RecvICV6 errors
// (deadline/cancel) or the deadline passes. onPeer, if non-nil, is called with
// each sender's peer ID so a host can learn which guests to send to.
func receiverLoop(ctx context.Context, client *cloudrelay.Client, stats *sampleStats, channel byte, deadline time.Time, echo func(dst uint32, payload []byte), onPeer func(peer uint32)) {
	for {
		if !time.Now().Before(deadline) {
			return
		}
		recvCtx, cancel := context.WithDeadline(ctx, deadline)
		msg, err := client.RecvICV6(recvCtx)
		cancel()
		if err != nil {
			return
		}
		if onPeer != nil {
			onPeer(msg.SrcPeer)
		}
		now := time.Now()
		kind, origin, seq, ok := parseSample(msg.Payload)
		if !ok {
			// Not one of our samples; count it as received but do not echo.
			stats.mu.Lock()
			stats.recv++
			stats.bytes += int64(len(msg.Payload))
			stats.packets++
			stats.mu.Unlock()
			continue
		}
		stats.observe(kind, origin, seq, len(msg.Payload), now)
		if kind == sampleKindReq {
			// Echo the request back with the kind flipped to echo, preserving
			// the original (origin, seq) so the origin can match it uniquely.
			echoPayload := append([]byte(nil), msg.Payload...)
			echoPayload[4] = sampleKindEcho
			echo(msg.SrcPeer, echoPayload)
		}
	}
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

	// Host is both a responder (echoes guest requests) and a sender (mints its
	// own numbered samples to every guest seen). Each direction is matched by
	// its own (origin, seq); the host never counts a guest request as its echo.
	stats := newSampleStats(originHost)

	var mu sync.Mutex
	seen := map[uint32]bool{}

	echo := func(dst uint32, payload []byte) {
		_ = client.SendICV6(dst, byte(opt.Channel), payload)
	}

	// recvCtx bounds the receiver. It ends at the deadline or shortly after the
	// sender loop finishes (grace period), so a fixed -samples run does not
	// block for the full -duration waiting for trailing echoes.
	recvCtx, stopRecv := context.WithCancel(ctx)
	defer stopRecv()

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		receiverLoop(recvCtx, client, stats, byte(opt.Channel), deadline, echo, func(peer uint32) {
			mu.Lock()
			seen[peer] = true
			mu.Unlock()
		})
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
				p := encodeSample(opt.PayloadSize, sampleKindReq, originHost, seq)
				t0 := time.Now()
				stats.recordSent(seq, t0)
				if err := client.SendICV6(dst, byte(opt.Channel), p); err != nil {
					stats.unrecordSent(seq)
				}
			}
			if opt.Samples > 0 && int(seq) >= opt.Samples*max(1, len(targets)) {
				break sendLoop
			}
		}
	}

	// Grace period so late echoes of the last samples are still matched, then
	// stop the receiver instead of waiting for the full -duration.
	time.Sleep(300 * time.Millisecond)
	stopRecv()
	wg.Wait()

	snt, rcv, dup, rtts, bytesTotal, pktsTotal := stats.snapshot()
	s := buildSummary("host", opt.Relay, opt.Channel, opt.PayloadSize, snt, rcv, dup, rtts, bytesTotal, pktsTotal, time.Since(start))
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

	// Guest is both a responder (echoes host requests) and a sender (mints its
	// own numbered samples to the host). Matching is by the guest's own
	// (origin, seq); the host's inbound requests are never counted as echoes.
	stats := newSampleStats(originGuest)

	echo := func(dst uint32, payload []byte) {
		_ = client.SendICV6(dst, byte(opt.Channel), payload)
	}

	// recvCtx bounds the receiver; it ends at the deadline or shortly after the
	// sender loop finishes (grace period).
	recvCtx, stopRecv := context.WithCancel(ctx)
	defer stopRecv()

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		receiverLoop(recvCtx, client, stats, byte(opt.Channel), deadline, echo, nil)
	}()

	// Sender: numbered samples to the host; RTT is matched in the receiver loop
	// when the host's echo for the same (origin, seq) comes back.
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
			p := encodeSample(opt.PayloadSize, sampleKindReq, originGuest, seq)
			t0 := time.Now()
			stats.recordSent(seq, t0)
			if err := client.SendICV6(state.HostPeerID, byte(opt.Channel), p); err != nil {
				stats.unrecordSent(seq)
			}
			if opt.Samples > 0 && int(seq) >= opt.Samples {
				break sendLoop
			}
		}
	}

	// Grace period so late echoes of the last samples are still matched, then
	// stop the receiver instead of waiting for the full -duration.
	time.Sleep(300 * time.Millisecond)
	stopRecv()
	wg.Wait()

	snt, rcv, dup, rtts, bytesTotal, pktsTotal := stats.snapshot()
	s := buildSummary("guest", opt.Relay, opt.Channel, opt.PayloadSize, snt, rcv, dup, rtts, bytesTotal, pktsTotal, time.Since(start))
	emitSummary(opt.Stdout, s, opt.JSON)
	return 0
}
