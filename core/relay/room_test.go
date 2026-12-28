package relay

import (
	"bytes"
	"civlink/core/icv6frame"
	"net/netip"
	"testing"
	"time"
)

func newTestServer(t *testing.T, cfg ServerConfig) *Server {
	t.Helper()
	cfg.Admin = Credential{42}
	s, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func testHandshake(t *testing.T, s *Server, kind Kind, prior Session, credential Credential, addr netip.AddrPort, now time.Time) (Packet, []byte) {
	t.Helper()
	id := randomID()
	body := make([]byte, handshakeSize(kind))
	copy(body, id[:])
	if kind != Create {
		copy(body[16:], prior.RoomID[:])
		be.PutUint64(body[32:], prior.RoomEpoch)
	}
	if kind == Resume {
		be.PutUint32(body[40:], prior.PeerID)
	}
	request := Packet{Kind: kind, Channel: ControlChannel, Seq: 1, Payload: body}
	var raw []byte
	for tries := 0; tries < 2; tries++ {
		raw, _ = Encode(request, derive(credential, "request/client"))
		out := s.handle(raw, addr, now)
		if len(out) != 1 || out[0].to != addr {
			t.Fatalf("expected response to %v for %d", addr, kind)
		}
		reply, err := parse(out[0].raw)
		if err != nil {
			t.Fatal(err)
		}
		if reply.Kind != Error || ErrorCode(reply.Payload[16]) != CodeCookie {
			return reply, raw
		}
		copy(body[len(body)-TagSize:], reply.Payload[17:])
	}
	t.Fatal("cookie challenge repeated")
	return Packet{}, nil
}

func requireSession(t *testing.T, pkt Packet) Session {
	t.Helper()
	if pkt.Kind != OK {
		t.Fatalf("expected OK, got kind %d", pkt.Kind)
	}
	state, err := decodeState(pkt.Payload)
	if err != nil {
		t.Fatal(err)
	}
	return state
}

func expectCode(t *testing.T, p Packet, want ErrorCode) {
	t.Helper()
	if p.Kind != Error || len(p.Payload) != 17 || ErrorCode(p.Payload[16]) != want {
		t.Fatalf("expected %v, got kind %d", want, p.Kind)
	}
}

func TestRoomControls(t *testing.T) {
	s := newTestServer(t, ServerConfig{RoomCapacity: 2, MaxRooms: 1, RoomTTL: time.Hour, InviteTTL: 30 * time.Minute})
	now := time.Now()
	hostAddr := netip.MustParseAddrPort("127.0.0.1:1001")
	guestAddr := netip.MustParseAddrPort("127.0.0.1:1002")
	newAddr := netip.MustParseAddrPort("127.0.0.1:1003")
	pkt, _ := testHandshake(t, s, Create, Session{}, Credential{7}, hostAddr, now)
	expectCode(t, pkt, CodeUnauthorized)
	pkt, createRaw := testHandshake(t, s, Create, Session{}, s.cfg.Admin, hostAddr, now)
	host := requireSession(t, pkt)
	if out := s.handle(createRaw, hostAddr, now); len(out) != 1 || !bytes.Equal(out[0].raw[HeaderSize:len(out[0].raw)-TagSize], pkt.Payload) {
		t.Fatal("CREATE retry differs")
	}
	if out := s.handle(createRaw, newAddr, now); len(out) != 0 {
		t.Fatal("CREATE retry accepted from another address")
	}
	pkt, _ = testHandshake(t, s, Create, Session{}, s.cfg.Admin, guestAddr, now)
	expectCode(t, pkt, CodeRoomFull)
	wrong := host
	wrong.RoomEpoch++
	pkt, _ = testHandshake(t, s, Join, wrong, host.JoinCapability, guestAddr, now)
	expectCode(t, pkt, CodeRoomMissing)
	pkt, _ = testHandshake(t, s, Join, host, Credential{7}, guestAddr, now)
	expectCode(t, pkt, CodeUnauthorized)
	pkt, joinRaw := testHandshake(t, s, Join, host, host.JoinCapability, guestAddr, now.Add(2*time.Second))
	guest := requireSession(t, pkt)
	if out := s.handle(joinRaw, guestAddr, now.Add(2*time.Second)); len(out) != 1 || !bytes.Equal(out[0].raw[HeaderSize:len(out[0].raw)-TagSize], pkt.Payload) {
		t.Fatal("JOIN retry differs")
	}
	pkt, _ = testHandshake(t, s, Join, host, host.JoinCapability, newAddr, now.Add(2*time.Second))
	expectCode(t, pkt, CodeRoomFull)
	s.cleanup(now.Add(48 * time.Second))
	if got := s.Snapshot(); got.Online != 0 || got.Members != 2 {
		t.Fatalf("idle member retention: %+v", got)
	}
	resumeAt := now.Add(50 * time.Second)
	pkt, resumeRaw := testHandshake(t, s, Resume, guest, guest.ResumeCapability, newAddr, resumeAt)
	newGuest := requireSession(t, pkt)
	if newGuest.PeerID != guest.PeerID || newGuest.Generation != guest.Generation+1 || newGuest.ResumeCapability == guest.ResumeCapability {
		t.Fatal("resume changed peer or reused old credentials")
	}
	if out := s.handle(resumeRaw, newAddr, resumeAt); len(out) != 1 || !bytes.Equal(out[0].raw[HeaderSize:len(out[0].raw)-TagSize], pkt.Payload) {
		t.Fatal("RESUME retry differs")
	}
	pkt, _ = testHandshake(t, s, Resume, guest, guest.ResumeCapability, guestAddr, resumeAt)
	expectCode(t, pkt, CodeUnauthorized)
	pkt, _ = testHandshake(t, s, Resume, host, host.ResumeCapability, hostAddr, now.Add(106*time.Second))
	expectCode(t, pkt, CodeExpired)
	s.cleanup(now.Add(107 * time.Second))
	if got := s.Snapshot(); got.Rooms != 0 || got.Members != 0 || got.Created != 1 || got.Joined != 1 || got.Resumed != 1 {
		t.Fatalf("room state: %+v", got)
	}
}

func TestRoutingAndRateLimits(t *testing.T) {
	s := newTestServer(t, ServerConfig{PeerPPS: 1})
	now := time.Now()
	hostAddr := netip.MustParseAddrPort("127.0.0.1:2001")
	aAddr := netip.MustParseAddrPort("127.0.0.1:2002")
	bAddr := netip.MustParseAddrPort("127.0.0.1:2003")
	p, _ := testHandshake(t, s, Create, Session{}, s.cfg.Admin, hostAddr, now)
	host := requireSession(t, p)
	p, _ = testHandshake(t, s, Join, host, host.JoinCapability, aAddr, now)
	guest := requireSession(t, p)
	p, _ = testHandshake(t, s, Join, host, host.JoinCapability, bAddr, now)
	other := requireSession(t, p)
	fragments, _ := icv6frame.FragmentInner(icv6frame.InnerKindData, 1, guest.Generation, 1, []byte("ICV6"), FragmentPayload)
	key := derive(guest.ResumeCapability, "member/client")
	send := func(src, dst uint32, seq uint64) []outbound {
		t.Helper()
		raw, err := Encode(Packet{Data, 1, src, dst, seq, fragments[0]}, key)
		if err != nil {
			t.Fatal(err)
		}
		return s.handle(raw, aAddr, now)
	}
	if len(send(other.PeerID, host.PeerID, 1)) != 0 ||
		len(send(guest.PeerID, other.PeerID, 1)) != 0 || len(send(guest.PeerID, 0, 1)) != 0 {
		t.Fatal("invalid route was forwarded")
	}
	out := send(guest.PeerID, host.PeerID, 1)
	if len(out) != 1 || out[0].to != hostAddr {
		t.Fatal("guest did not reach host")
	}
	if packet, err := Decode(out[0].raw, derive(host.ResumeCapability, "member/server")); err != nil || packet.SrcPeer != guest.PeerID {
		t.Fatalf("forwarded identity or HMAC incorrect: %v", err)
	}
	if len(send(guest.PeerID, host.PeerID, 1)) != 0 ||
		len(send(guest.PeerID, host.PeerID, 2)) != 1 ||
		len(send(guest.PeerID, host.PeerID, 3)) != 0 {
		t.Fatal("replay or burst limit failure")
	}
	if got := s.Snapshot(); got.Replay != 1 || got.Unauthorized != 1 || got.Unroutable != 2 || got.Limited != 1 {
		t.Fatalf("drop counters: %+v", got)
	}
}

func TestInvitationExpiryAndRotateRetry(t *testing.T) {
	s := newTestServer(t, ServerConfig{InviteTTL: 3 * time.Second})
	now := time.Now()
	hostAddr := netip.MustParseAddrPort("127.0.0.1:3001")
	guestAddr := netip.MustParseAddrPort("127.0.0.1:3002")
	p, _ := testHandshake(t, s, Create, Session{}, s.cfg.Admin, hostAddr, now)
	host := requireSession(t, p)
	p, _ = testHandshake(t, s, Join, host, host.JoinCapability, guestAddr, now.Add(4*time.Second))
	expectCode(t, p, CodeExpired)
	key := derive(host.ResumeCapability, "member/client")
	id := randomID()
	var first []byte
	for seq := uint64(1); seq <= 2; seq++ {
		raw, _ := Encode(Packet{RotateInvite, ControlChannel, host.PeerID, 0, seq, id[:]}, key)
		out := s.handle(raw, hostAddr, now.Add(4*time.Second))
		if len(out) != 1 {
			t.Fatal("ROTATE response missing")
		}
		p, err := Decode(out[0].raw, derive(host.ResumeCapability, "member/server"))
		if err != nil || p.Kind != OK || p.Seq != seq {
			t.Fatalf("ROTATE reply %d: %v", seq, err)
		}
		if seq == 1 {
			first = append([]byte(nil), p.Payload...)
		} else if !bytes.Equal(p.Payload, first) {
			t.Fatal("ROTATE retry changed the result")
		}
	}
	if s.stats.Rotated != 1 {
		t.Fatal("ROTATE executed twice")
	}
	p, _ = testHandshake(t, s, Join, host, host.JoinCapability, guestAddr, now.Add(5*time.Second))
	expectCode(t, p, CodeUnauthorized)
	p, _ = testHandshake(t, s, Join, host, Credential(first[16:48]), guestAddr, now.Add(5*time.Second))
	requireSession(t, p)
}
