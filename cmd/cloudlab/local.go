package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"civlink/core/bridge"
	cloudrelay "civlink/core/relay"
)

// localOptions configures the in-process loopback simulation.
type localOptions struct {
	Guests  int
	Rounds  int
	Verbose bool
	Stdout  io.Writer
	Stderr  io.Writer
}

// tester accumulates assertions for the local mode.
type tester struct {
	out     io.Writer
	verbose bool
	pass    int
	fail    int
	failed  []string
}

func (t *tester) ok(name string) {
	t.pass++
	if t.verbose {
		fmt.Fprintf(t.out, "  PASS %s\n", name)
	}
}

func (t *tester) bad(name string, format string, a ...any) {
	t.fail++
	msg := fmt.Sprintf(format, a...)
	t.failed = append(t.failed, name+": "+msg)
	fmt.Fprintf(t.out, "  FAIL %s: %s\n", name, msg)
}

// check records a boolean assertion.
func (t *tester) check(name string, cond bool, format string, a ...any) bool {
	if cond {
		t.ok(name)
		return true
	}
	t.bad(name, format, a...)
	return false
}

// testAdminCredential is a fixed, obviously-fake credential used only by the
// local loopback relay. It is never a production administrator credential.
var testAdminCredential = cloudrelay.Credential{
	0xC1, 0x0D, 0x1A, 0xB0, 0x00, 0x11, 0x22, 0x33,
	0x44, 0x55, 0x66, 0x77, 0x88, 0x99, 0xAA, 0xBB,
	0xCC, 0xDD, 0xEE, 0xFF, 0x01, 0x23, 0x45, 0x67,
	0x89, 0xAB, 0xCD, 0xEF, 0xFE, 0xDC, 0xBA, 0x98,
}

// startLocalRelay starts a CVLR v2 relay on 127.0.0.1:0 and returns its
// endpoint. The caller must Close the returned server.
func startLocalRelay() (*cloudrelay.Server, string, error) {
	srv, err := cloudrelay.NewServer(cloudrelay.ServerConfig{Admin: testAdminCredential})
	if err != nil {
		return nil, "", err
	}
	// The v1 relay token is required by StartRelayWithProtocol but is unused by
	// the CVL2 protocol path; any nonzero value works for loopback.
	rs, err := bridge.StartRelayWithProtocol("127.0.0.1:0", 1, srv)
	if err != nil {
		return nil, "", err
	}
	return srv, rs.LocalAddr().String(), nil
}

func newLocalClient(ctx context.Context, endpoint string, admin cloudrelay.Credential) (*cloudrelay.Client, error) {
	return cloudrelay.Dial(ctx, cloudrelay.ClientConfig{
		Endpoint:       endpoint,
		Admin:          admin,
		Heartbeat:      100 * time.Millisecond,
		ReconnectAfter: 400 * time.Millisecond,
	})
}

// payload returns a deterministic byte pattern for size bytes.
func payload(size int, seed byte) []byte {
	data := make([]byte, size)
	for i := range data {
		data[i] = byte(i*31+int(seed)) ^ seed
	}
	return data
}

func runLocal(ctx context.Context, opt localOptions) int {
	if opt.Stdout == nil {
		opt.Stdout = os.Stdout
	}
	if opt.Stderr == nil {
		opt.Stderr = os.Stderr
	}
	if opt.Guests < 1 || opt.Guests > 15 {
		fmt.Fprintf(opt.Stderr, "cloudlab: -guests must be 1..15 (host + guests <= 16), got %d\n", opt.Guests)
		return 2
	}
	if opt.Rounds < 1 {
		fmt.Fprintf(opt.Stderr, "cloudlab: -rounds must be >= 1, got %d\n", opt.Rounds)
		return 2
	}

	t := &tester{out: opt.Stdout, verbose: opt.Verbose}
	fmt.Fprintf(opt.Stdout, "cloudlab local: loopback CVLR v2 simulation, guests=%d rounds=%d\n", opt.Guests, opt.Rounds)

	srv, endpoint, err := startLocalRelay()
	if err != nil {
		fmt.Fprintf(opt.Stderr, "cloudlab: start local relay: %v\n", err)
		return 1
	}
	_ = srv
	fmt.Fprintf(opt.Stdout, "local relay: %s (test admin credential, not production)\n", endpoint)

	// Use a child context so a stuck client cannot hang the whole run.
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	ok := runLocalScenarios(runCtx, endpoint, opt, t)
	_ = srv

	fmt.Fprintf(opt.Stdout, "\ncloudlab local: asserts=%d fails=%d\n", t.pass, t.fail)
	if !ok || t.fail != 0 {
		for _, f := range t.failed {
			fmt.Fprintf(opt.Stdout, "  - %s\n", f)
		}
		fmt.Fprintln(opt.Stdout, "CLOUDLAB FAIL")
		return 1
	}
	fmt.Fprintln(opt.Stdout, "CLOUDLAB ALL PASS")
	return 0
}

func runLocalScenarios(ctx context.Context, endpoint string, opt localOptions, t *tester) bool {
	// --- Room creation and joins ---
	host, room, err := createHost(ctx, endpoint)
	if !t.check("host.create", err == nil, "CreateRoom: %v", err) {
		return false
	}
	defer host.Close()
	t.check("host.peer", room.PeerID == room.HostPeerID && room.HostPeerID == 1,
		"host peerID=%d hostPeerID=%d", room.PeerID, room.HostPeerID)

	// The live loopback endpoint (127.0.0.1) is not a public address, so the
	// actual joins use the Invite struct directly. CLB3 encode/decode is
	// exercised separately against a public-shaped endpoint to validate the
	// wire format used by the host/guest cross-network mode.
	invite := room.Invitation("cloudlab", endpoint)
	clb3Invite := room.Invitation("cloudlab", "relay.cloudlab.example:34800")
	inviteCode, err := cloudrelay.EncodeInvite(clb3Invite)
	if !t.check("invite.encode", err == nil && len(inviteCode) > 0, "EncodeInvite: %v", err) {
		return false
	}
	decoded, err := cloudrelay.DecodeInvite(inviteCode)
	t.check("invite.decode", err == nil && decoded.RoomID == room.RoomID && decoded.RoomEpoch == room.RoomEpoch &&
		decoded.JoinCapability == room.JoinCapability,
		"DecodeInvite round-trip: %v", err)

	// --- Negative cases: wrong admin credential and wrong invite ---
	badAdmin, err := newLocalClient(ctx, endpoint, cloudrelay.Credential{0xDE, 0xAD, 0xBE, 0xEF})
	if err == nil {
		_, cerr := badAdmin.CreateRoom(ctx)
		t.check("neg.badadmin", errors.Is(cerr, cloudrelay.CodeUnauthorized),
			"wrong admin credential accepted: %v", cerr)
		badAdmin.Close()
	} else {
		t.bad("neg.badadmin", "dial: %v", err)
	}

	badInvite := invite
	badInvite.JoinCapability[0] ^= 0xFF
	badGuest, err := newLocalClient(ctx, endpoint, cloudrelay.Credential{})
	if err == nil {
		_, jerr := badGuest.JoinRoom(ctx, badInvite)
		t.check("neg.badinvite", jerr != nil, "tampered invite accepted: %v", jerr)
		badGuest.Close()
	} else {
		t.bad("neg.badinvite", "dial: %v", err)
	}

	wrongEpoch := invite
	wrongEpoch.RoomEpoch++
	weGuest, err := newLocalClient(ctx, endpoint, cloudrelay.Credential{})
	if err == nil {
		_, jerr := weGuest.JoinRoom(ctx, wrongEpoch)
		t.check("neg.wrongepoch", jerr != nil, "wrong epoch accepted: %v", jerr)
		weGuest.Close()
	} else {
		t.bad("neg.wrongepoch", "dial: %v", err)
	}

	// --- Join the requested number of guests ---
	type member struct {
		client *cloudrelay.Client
		state  cloudrelay.Session
	}
	guests := make([]member, 0, opt.Guests)
	for i := 0; i < opt.Guests; i++ {
		gc, err := newLocalClient(ctx, endpoint, cloudrelay.Credential{})
		if err != nil {
			t.bad(fmt.Sprintf("guest%d.dial", i), "%v", err)
			continue
		}
		st, err := gc.JoinRoom(ctx, invite)
		if err != nil {
			t.bad(fmt.Sprintf("guest%d.join", i), "%v", err)
			gc.Close()
			continue
		}
		guests = append(guests, member{gc, st})
	}
	t.check("guests.joined", len(guests) == opt.Guests, "joined %d/%d guests", len(guests), opt.Guests)
	defer func() {
		for _, g := range guests {
			g.client.Close()
		}
	}()
	if len(guests) != opt.Guests {
		return false
	}

	// Distinct peer IDs, none equal to the host.
	seen := map[uint32]bool{room.PeerID: true}
	distinct := true
	for _, g := range guests {
		if seen[g.state.PeerID] || g.state.PeerID == g.state.HostPeerID {
			distinct = false
		}
		seen[g.state.PeerID] = true
	}
	t.check("guests.distinct", distinct, "duplicate or host-colliding guest peer IDs")

	// --- Data plane: guest -> host uplink, host -> guest downlink ---
	sizes := []int{1, 1135, 1136, 1137, 1200, 4096, 4116}
	channels := []byte{0, 1, 2, 3, 4}
	dataOK := true

	// Full size x channel matrix runs on the host <-> guest0 pair only, so the
	// per-peer rate limit is never stressed and every boundary is exercised.
	// A per-operation timeout keeps a dropped datagram from hanging the run.
	for round := 0; round < opt.Rounds; round++ {
		g := guests[0]
		for _, ch := range channels {
			for _, size := range sizes {
				seed := byte(round*97 + int(ch)*7 + size)
				up := payload(size, seed)
				if err := g.client.SendICV6(room.PeerID, ch, up); err != nil {
					t.bad(fmt.Sprintf("uplink.c%d.s%d", ch, size), "send: %v", err)
					dataOK = false
					continue
				}
				msg, err := recvWithTimeout(ctx, host)
				if err != nil {
					t.bad(fmt.Sprintf("uplink.c%d.s%d", ch, size), "recv: %v", err)
					dataOK = false
					continue
				}
				if msg.SrcPeer != g.state.PeerID || msg.Channel != ch || !bytes.Equal(msg.Payload, up) {
					t.bad(fmt.Sprintf("uplink.c%d.s%d", ch, size),
						"mismatch src=%d ch=%d len=%d", msg.SrcPeer, msg.Channel, len(msg.Payload))
					dataOK = false
					continue
				}
				t.ok(fmt.Sprintf("uplink.c%d.s%d", ch, size))

				// Downlink host -> guest0 on the same channel.
				down := payload(size, seed^0x5A)
				if err := host.SendICV6(g.state.PeerID, ch, down); err != nil {
					t.bad(fmt.Sprintf("downlink.c%d.s%d", ch, size), "send: %v", err)
					dataOK = false
					continue
				}
				dmsg, err := recvWithTimeout(ctx, g.client)
				if err != nil {
					t.bad(fmt.Sprintf("downlink.c%d.s%d", ch, size), "recv: %v", err)
					dataOK = false
					continue
				}
				if dmsg.SrcPeer != room.PeerID || dmsg.Channel != ch || !bytes.Equal(dmsg.Payload, down) {
					t.bad(fmt.Sprintf("downlink.c%d.s%d", ch, size),
						"mismatch src=%d ch=%d", dmsg.SrcPeer, dmsg.Channel)
					dataOK = false
					continue
				}
				t.ok(fmt.Sprintf("downlink.c%d.s%d", ch, size))
			}
		}
	}

	// Capacity round-trip: every guest (including the 16th member) must be able
	// to exchange one uplink and one downlink without disturbing the others.
	for gi, g := range guests {
		probe := payload(256, byte(gi+1))
		if err := g.client.SendICV6(room.PeerID, 0, probe); err != nil {
			t.bad(fmt.Sprintf("capacity.g%d.up", gi), "send: %v", err)
			dataOK = false
			continue
		}
		msg, err := recvFrom(ctx, host, g.state.PeerID)
		if err != nil || !bytes.Equal(msg.Payload, probe) {
			t.bad(fmt.Sprintf("capacity.g%d.up", gi), "recv: %v", err)
			dataOK = false
			continue
		}
		t.ok(fmt.Sprintf("capacity.g%d.up", gi))
		back := payload(256, byte(gi+100))
		if err := host.SendICV6(g.state.PeerID, 1, back); err != nil {
			t.bad(fmt.Sprintf("capacity.g%d.down", gi), "send: %v", err)
			dataOK = false
			continue
		}
		dmsg, err := recvWithTimeout(ctx, g.client)
		if err != nil || !bytes.Equal(dmsg.Payload, back) || dmsg.SrcPeer != room.PeerID {
			t.bad(fmt.Sprintf("capacity.g%d.down", gi), "recv: %v", err)
			dataOK = false
			continue
		}
		t.ok(fmt.Sprintf("capacity.g%d.down", gi))
	}

	// --- Oversize (4117) must be rejected at the client ---
	if err := guests[0].client.SendICV6(room.PeerID, 0, make([]byte, bridge.MaxICV6Datagram+1)); !errors.Is(err, bridge.ErrPayloadTooLarge) {
		t.bad("oversize.4117", "4117-byte ICV6 not rejected: %v", err)
		dataOK = false
	} else {
		t.ok("oversize.4117")
	}

	// --- Guest -> guest must be rejected by the client (host relays) ---
	if len(guests) >= 2 {
		if err := guests[0].client.SendICV6(guests[1].state.PeerID, 0, []byte{1}); !errors.Is(err, cloudrelay.CodeInvalid) {
			t.bad("guest2guest.reject", "guest-to-guest not rejected: %v", err)
			dataOK = false
		} else {
			t.ok("guest2guest.reject")
		}
		// Host relay semantics: guest0 -> host -> guest1.
		relayPayload := payload(512, 0x33)
		if err := guests[0].client.SendICV6(room.PeerID, 2, relayPayload); err != nil {
			t.bad("relay.up", "send: %v", err)
			dataOK = false
		} else if msg, err := host.RecvICV6(ctx); err != nil || !bytes.Equal(msg.Payload, relayPayload) {
			t.bad("relay.up", "recv: %v", err)
			dataOK = false
		} else {
			t.ok("relay.up")
			if err := host.SendICV6(guests[1].state.PeerID, 2, msg.Payload); err != nil {
				t.bad("relay.down", "send: %v", err)
				dataOK = false
			} else if fwd, err := guests[1].client.RecvICV6(ctx); err != nil || !bytes.Equal(fwd.Payload, relayPayload) || fwd.SrcPeer != room.PeerID {
				t.bad("relay.down", "recv: %v", err)
				dataOK = false
			} else {
				t.ok("relay.down")
			}
		}
	}

	// --- Multi-room isolation: a second room must not leak into the first ---
	isoOK := testMultiRoomIsolation(ctx, endpoint, host, room, guests[0].client, guests[0].state, t)

	// --- Lifecycle: RESUME reconnect and continued traffic ---
	resumeOK := testResume(ctx, endpoint, host, room, guests[0].client, guests[0].state, t)

	return dataOK && isoOK && resumeOK && t.fail == 0
}

// opRecvTimeout bounds a single RecvICV6 so a dropped datagram fails fast
// instead of blocking until the overall run deadline.
const opRecvTimeout = 3 * time.Second

// recvWithTimeout receives one datagram with a bounded timeout.
func recvWithTimeout(ctx context.Context, c *cloudrelay.Client) (cloudrelay.Datagram, error) {
	rctx, cancel := context.WithTimeout(ctx, opRecvTimeout)
	defer cancel()
	return c.RecvICV6(rctx)
}

// recvFrom receives datagrams until one arrives from the given peer or the
// timeout elapses. Other peers' datagrams are skipped (they are covered by
// their own capacity checks).
func recvFrom(ctx context.Context, c *cloudrelay.Client, peer uint32) (cloudrelay.Datagram, error) {
	deadline := time.Now().Add(opRecvTimeout)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return cloudrelay.Datagram{}, context.DeadlineExceeded
		}
		rctx, cancel := context.WithTimeout(ctx, remaining)
		msg, err := c.RecvICV6(rctx)
		cancel()
		if err != nil {
			return cloudrelay.Datagram{}, err
		}
		if msg.SrcPeer == peer {
			return msg, nil
		}
	}
}

func createHost(ctx context.Context, endpoint string) (*cloudrelay.Client, cloudrelay.Session, error) {
	c, err := newLocalClient(ctx, endpoint, testAdminCredential)
	if err != nil {
		return nil, cloudrelay.Session{}, err
	}
	room, err := c.CreateRoom(ctx)
	if err != nil {
		c.Close()
		return nil, cloudrelay.Session{}, err
	}
	return c, room, nil
}

// testMultiRoomIsolation creates a second room and verifies that data sent in
// it is only received within that room, never leaking to the first room.
func testMultiRoomIsolation(ctx context.Context, endpoint string, host *cloudrelay.Client, room cloudrelay.Session, firstGuest *cloudrelay.Client, firstState cloudrelay.Session, t *tester) bool {
	host2, room2, err := createHost(ctx, endpoint)
	if !t.check("iso.create2", err == nil, "second CreateRoom: %v", err) {
		return false
	}
	defer host2.Close()
	if !t.check("iso.distinctroom", room2.RoomID != room.RoomID, "rooms share an ID") {
		return false
	}
	g2, err := newLocalClient(ctx, endpoint, cloudrelay.Credential{})
	if err != nil {
		t.bad("iso.guest2", "dial: %v", err)
		return false
	}
	defer g2.Close()
	st2, err := g2.JoinRoom(ctx, room2.Invitation("cloudlab", endpoint))
	if !t.check("iso.guest2.join", err == nil, "join second room: %v", err) {
		return false
	}
	// Second room traffic is delivered only inside the second room.
	probe := payload(64, 0x77)
	if err := g2.SendICV6(room2.PeerID, 0, probe); err != nil {
		t.bad("iso.send2", "send: %v", err)
		return false
	}
	if msg, err := host2.RecvICV6(ctx); err != nil || !bytes.Equal(msg.Payload, probe) {
		t.bad("iso.recv2", "recv: %v", err)
		return false
	}
	t.ok("iso.recv2")
	// The first room's host must not have received the second room's data.
	brief, stop := context.WithTimeout(ctx, 120*time.Millisecond)
	defer stop()
	if _, err := host.RecvICV6(brief); !errors.Is(err, context.DeadlineExceeded) {
		t.bad("iso.noleak", "first room received cross-room data: %v", err)
		return false
	}
	t.ok("iso.noleak")
	// Sanity: second room guest still works after the isolation probe.
	if err := host2.SendICV6(st2.PeerID, 1, probe); err != nil {
		t.bad("iso.down2", "send: %v", err)
		return false
	}
	if msg, err := g2.RecvICV6(ctx); err != nil || !bytes.Equal(msg.Payload, probe) {
		t.bad("iso.down2", "recv: %v", err)
		return false
	}
	t.ok("iso.down2")
	return true
}

// testResume forces a socket failure on a guest and verifies the client
// reconnects (RESUME) with the same peer ID and continues to exchange data.
func testResume(ctx context.Context, endpoint string, host *cloudrelay.Client, room cloudrelay.Session, guest *cloudrelay.Client, state cloudrelay.Session, t *tester) bool {
	// Trigger a fresh association by resuming explicitly with a new socket.
	resumed, err := guest.Resume(ctx)
	if !t.check("resume.ok", err == nil, "Resume: %v", err) {
		return false
	}
	if !t.check("resume.samepeer", resumed.PeerID == state.PeerID, "peer changed %d -> %d", state.PeerID, resumed.PeerID) {
		return false
	}
	t.check("resume.generation", resumed.Generation > state.Generation,
		"generation did not advance: %d -> %d", state.Generation, resumed.Generation)

	// Traffic continues after resume.
	after := payload(300, 0x42)
	if err := guest.SendICV6(room.PeerID, 0, after); err != nil {
		t.bad("resume.traffic", "send after resume: %v", err)
		return false
	}
	msg, err := host.RecvICV6(ctx)
	if err != nil || msg.SrcPeer != state.PeerID || !bytes.Equal(msg.Payload, after) {
		t.bad("resume.traffic", "recv after resume: %v", err)
		return false
	}
	t.ok("resume.traffic")

	// Snapshot shows a reconnect was recorded.
	if snap := guest.Snapshot(); snap.Reconnected < 1 || !snap.Connected {
		t.bad("resume.stats", "reconnect stats: connected=%v reconnected=%d", snap.Connected, snap.Reconnected)
		return false
	}
	t.ok("resume.stats")
	return true
}
