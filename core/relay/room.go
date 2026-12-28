package relay

import (
	"net/netip"
	"time"
)

const hostPeerID uint32 = 1

type Room struct {
	id                     RoomID
	epoch                  uint64
	expires, inviteExpires time.Time
	join                   Credential
	nextPeer               uint32
	members                map[uint32]*Member
	output                 bucket
}

type Member struct {
	room                   *Room
	id, generation         uint32
	addr                   netip.AddrPort
	lastSeen               time.Time
	resume, inKey, outKey  Credential
	inSeq                  replay
	outSeq                 uint64
	input, output, control bucket
}

func (m *Member) bind(addr netip.AddrPort, now time.Time) {
	m.generation++
	m.addr = addr
	m.lastSeen = now
	m.resume = randomCredential()
	m.inKey = derive(m.resume, "member/client")
	m.outKey = derive(m.resume, "member/server")
	m.inSeq, m.outSeq = replay{}, 0
}

func (m *Member) session() Session {
	r := m.room
	s := Session{
		RoomID: r.id, RoomEpoch: r.epoch, PeerID: m.id, HostPeerID: hostPeerID,
		Generation: m.generation, RoomExpiresAt: r.expires.Unix(), ResumeCapability: m.resume,
	}
	if m.id == hostPeerID {
		s.JoinCapability, s.InviteExpiresAt = r.join, r.inviteExpires.Unix()
	}
	return s
}

func (r *Room) rotate(now time.Time, ttl time.Duration) {
	r.join = randomCredential()
	r.inviteExpires = now.Add(ttl)
	if r.expires.Before(r.inviteExpires) {
		r.inviteExpires = r.expires
	}
}

func (r *Room) add(addr netip.AddrPort, now time.Time) *Member {
	m := &Member{room: r, id: r.nextPeer}
	r.nextPeer++
	m.bind(addr, now)
	r.members[m.id] = m
	return m
}

type outbound struct {
	to  netip.AddrPort
	raw []byte
}

func (m *Member) packet(kind Kind, channel byte, src uint32, payload []byte) outbound {
	m.outSeq++
	p := Packet{Kind: kind, Channel: channel, SrcPeer: src, DstPeer: m.id, Seq: m.outSeq, Payload: payload}
	raw, _ := Encode(p, m.outKey) // called only with validated or server-generated packets
	return outbound{m.addr, raw}
}
