package relay

import (
	"civlink/core/icv6frame"
	"crypto/hmac"
	"errors"
	"net"
	"net/netip"
	"sync"
	"time"
)

const (
	cookiePeriod      = 15 * time.Second
	requestTTL        = 60 * time.Second
	maxCachedRequests = 4096
	maxSourceBuckets  = 2048
)

// ServerConfig holds limits. Zero values select the documented defaults.
type ServerConfig struct {
	Admin                                        Credential
	MaxRooms, MaxMembers, RoomCapacity           int
	PeerPPS, PeerBPS, RoomPPS, RoomBPS           int
	RoomTTL, InviteTTL, IdleTimeout, ResumeGrace time.Duration
}

type ServerStats struct {
	Rooms, Members, Online                                                     int
	Received, ReceivedBytes, Forwarded, ForwardedBytes, SendErrors             uint64
	Created, Joined, Resumed, Rotated                                          uint64
	Malformed, Unsupported, Unauthorized, Replay, Limited, Unroutable, Expired uint64
}

type controlKey struct {
	kind Kind
	id   requestID
	room RoomID
	peer uint32
}

type controlResult struct {
	until      time.Time
	member     *Member
	addr       netip.AddrPort
	generation uint32
	auth       Credential
	raw        []byte
}

type Server struct {
	mu          sync.Mutex
	cfg         ServerConfig
	secret      Credential
	rooms       map[RoomID]*Room
	byAddr      map[netip.AddrPort]*Member
	cache       map[controlKey]controlResult
	members     int
	source      map[netip.Addr]*bucket
	handshakes  bucket
	stats       ServerStats
	nextCleanup time.Time
}

func NewServer(cfg ServerConfig) (*Server, error) {
	if cfg.Admin == (Credential{}) {
		return nil, errors.New("CVLR v2: administrator credential required")
	}
	for _, limit := range []struct {
		field *int
		value int
	}{
		{&cfg.MaxRooms, 64}, {&cfg.MaxMembers, 512}, {&cfg.RoomCapacity, 16},
		{&cfg.PeerPPS, 250}, {&cfg.PeerBPS, 256 << 10},
		{&cfg.RoomPPS, 4000}, {&cfg.RoomBPS, 4 << 20},
	} {
		if *limit.field == 0 {
			*limit.field = limit.value
		}
		if *limit.field < 0 {
			return nil, errors.New("CVLR v2: limits must be positive")
		}
	}
	if cfg.RoomCapacity > 16 {
		return nil, errors.New("CVLR v2: room capacity exceeds 16")
	}
	for _, limit := range []struct {
		field *time.Duration
		value time.Duration
	}{
		{&cfg.RoomTTL, 24 * time.Hour}, {&cfg.InviteTTL, 4 * time.Hour},
		{&cfg.IdleTimeout, 45 * time.Second}, {&cfg.ResumeGrace, time.Minute},
	} {
		if *limit.field == 0 {
			*limit.field = limit.value
		}
		if *limit.field < 0 {
			return nil, errors.New("CVLR v2: durations must be positive")
		}
	}
	return &Server{
		cfg: cfg, secret: randomCredential(), rooms: make(map[RoomID]*Room),
		byAddr: make(map[netip.AddrPort]*Member), cache: make(map[controlKey]controlResult),
		source: make(map[netip.Addr]*bucket),
	}, nil
}

func (s *Server) Snapshot() ServerStats {
	s.mu.Lock()
	defer s.mu.Unlock()
	stats := s.stats
	stats.Rooms, stats.Members, stats.Online = len(s.rooms), s.members, len(s.byAddr)
	return stats
}

// AdminSnapshot copies a consistent, read-only view of the server state under
// s.mu. The returned value owns all its memory; callers encode it after the
// lock is released. It deliberately carries no credential, key or address.
func (s *Server) AdminSnapshot(now time.Time) AdminSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	snap := AdminSnapshot{
		Now: now, Stats: s.stats, Limits: AdminLimits{
			MaxRooms: s.cfg.MaxRooms, MaxMembers: s.cfg.MaxMembers, RoomCapacity: s.cfg.RoomCapacity,
			RoomPPS: s.cfg.RoomPPS, RoomBPS: s.cfg.RoomBPS,
			RoomTTL: s.cfg.RoomTTL, InviteTTL: s.cfg.InviteTTL,
			IdleTimeout: s.cfg.IdleTimeout, ResumeGrace: s.cfg.ResumeGrace,
		},
	}
	snap.Stats.Rooms, snap.Stats.Members, snap.Stats.Online = len(s.rooms), s.members, len(s.byAddr)
	if n := len(s.rooms); n > 0 {
		snap.Rooms = make([]AdminRoom, 0, n)
	}
	for _, r := range s.rooms {
		room := AdminRoom{
			ID: r.id, Epoch: r.epoch, ExpiresAt: r.expires, InviteExpiresAt: r.inviteExpires,
			State: AdminRoomActive, Capacity: s.cfg.RoomCapacity, RoomTTL: s.cfg.RoomTTL,
			Members: make([]AdminMember, 0, len(r.members)),
		}
		for _, m := range r.members {
			online := m.addr.IsValid() && now.Before(m.lastSeen.Add(s.cfg.IdleTimeout))
			idle := m.lastSeen.Add(s.cfg.IdleTimeout)
			member := AdminMember{
				PeerID: m.id, Host: m.id == hostPeerID, Online: online, LastSeen: m.lastSeen,
				Generation: m.generation, IdleDeadlineAt: idle, ExpiresAt: idle.Add(s.cfg.ResumeGrace),
			}
			if online {
				room.Online++
			}
			room.Members = append(room.Members, member)
		}
		snap.Rooms = append(snap.Rooms, room)
	}
	return snap
}

// handleUDP performs bounded processing without holding the room lock when writing.
func (s *Server) handleUDP(conn *net.UDPConn, raw []byte, from *net.UDPAddr, now time.Time) {
	s.mu.Lock()
	out := s.cleanup(now)
	out = append(out, s.handle(raw, from.AddrPort(), now)...)
	s.mu.Unlock()
	s.write(conn, out)
}

// tickUDP expires rooms and members even when the listener is idle.
func (s *Server) tickUDP(conn *net.UDPConn, now time.Time) {
	s.mu.Lock()
	out := s.cleanup(now)
	s.mu.Unlock()
	s.write(conn, out)
}

func (s *Server) write(conn *net.UDPConn, out []outbound) {
	if len(out) == 0 {
		return
	}
	// One deadline covers the whole batch: a per-packet SetWriteDeadline is an
	// extra syscall on the hot forwarding path and gives each packet a fresh
	// 5 ms budget. Forwarded counters are accumulated locally and published in
	// one lock acquisition instead of one per datagram.
	var forwarded, forwardedBytes uint64
	var sendErrs uint64
	deadline := time.Now().Add(5 * time.Millisecond)
	_ = conn.SetWriteDeadline(deadline)
	for _, p := range out {
		n, err := conn.WriteToUDPAddrPort(p.raw, p.to)
		if err != nil {
			sendErrs++
		} else if Kind(p.raw[5]) == Data {
			forwarded++
			forwardedBytes += uint64(n)
		}
	}
	_ = conn.SetWriteDeadline(time.Time{})
	s.mu.Lock()
	s.stats.SendErrors += sendErrs
	s.stats.Forwarded += forwarded
	s.stats.ForwardedBytes += forwardedBytes
	s.mu.Unlock()
}

func (s *Server) handle(raw []byte, addr netip.AddrPort, now time.Time) []outbound {
	s.stats.Received++
	s.stats.ReceivedBytes += uint64(len(raw))
	p, err := parse(raw)
	if err != nil {
		if errors.Is(err, ErrVersion) {
			s.stats.Unsupported++
			if size := handshakeSize(p.Kind); size > 0 && p.SrcPeer == 0 && p.DstPeer == 0 &&
				len(p.Payload) == size && p.Seq == 1 && s.allowHandshake(now, addr.Addr(), len(raw)) {
				return handshakeError(addr, p.Seq, requestID(p.Payload[:16]), CodeVersion, Credential{}, nil)
			}
		} else {
			s.stats.Malformed++
		}
		return nil
	}
	if p.Kind == Create || p.Kind == Join || p.Kind == Resume {
		return s.handshake(raw, p, addr, now)
	}
	m := s.byAddr[addr]
	if m == nil || p.SrcPeer != m.id || !verify(raw, m.inKey) {
		s.stats.Unauthorized++
		return nil
	}
	r := m.room
	if !now.Before(r.expires) || !now.Before(m.lastSeen.Add(s.cfg.IdleTimeout)) {
		s.stats.Expired++
		return nil
	}
	if p.Kind == Data {
		if p.DstPeer == 0 || p.DstPeer == m.id || (m.id != hostPeerID && p.DstPeer != hostPeerID) ||
			!validFragment(p.Payload, p.Channel) || be.Uint32(p.Payload[18:22]) != m.generation {
			s.stats.Unroutable++
			return nil
		}
	} else if p.DstPeer != 0 || !validMemberControl(p) {
		s.stats.Malformed++
		return nil
	}
	if !m.inSeq.accept(p.Seq) {
		s.stats.Replay++
		return nil
	}
	if p.Kind != Data && !m.control.allow(now, len(raw), 16, 4096) {
		s.stats.Limited++
		return nil
	}
	m.lastSeen = now
	switch p.Kind {
	case Ping:
		return []outbound{m.packet(Pong, ControlChannel, 0, p.Payload)}
	case Leave:
		if m.id != hostPeerID {
			return s.removeMember(m, now)
		}
		return s.removeRoom(r, CodeExpired, now)
	case CloseRoom:
		if m.id == hostPeerID {
			return s.removeRoom(r, CodeExpired, now)
		}
		s.stats.Unauthorized++
	case RotateInvite:
		return s.rotate(m, p, now)
	case Data:
		dst := r.members[p.DstPeer]
		if dst == nil || !dst.addr.IsValid() || !now.Before(dst.lastSeen.Add(s.cfg.IdleTimeout)) {
			s.stats.Unroutable++
			return nil
		}
		if !m.input.allow(now, len(raw), s.cfg.PeerPPS, s.cfg.PeerBPS) ||
			!dst.output.allow(now, len(raw), s.cfg.PeerPPS, s.cfg.PeerBPS) ||
			!r.output.allow(now, len(raw), s.cfg.RoomPPS, s.cfg.RoomBPS) {
			s.stats.Limited++
			return nil
		}
		return []outbound{dst.packet(Data, p.Channel, m.id, p.Payload)}
	}
	return nil
}

func validFragment(body []byte, channel byte) bool {
	if len(body) < icv6frame.InnerHdrLen || body[3] != icv6frame.InnerKindData || body[4] != channel ||
		be.Uint32(body[10:14]) == 0 || be.Uint32(body[14:18]) == 0 || be.Uint32(body[18:22]) == 0 ||
		be.Uint16(body[22:24]) > FragmentPayload {
		return false
	}
	step := uint32(be.Uint16(body[22:24]))
	total := be.Uint32(body[14:18])
	if step < 128 || uint32(be.Uint16(body[8:10])) != (total+step-1)/step {
		return false
	}
	return icv6frame.ValidateInnerFragment(body) == nil
}

func validMemberControl(p Packet) bool {
	switch p.Kind {
	case Ping:
		return len(p.Payload) == 8
	case Leave, CloseRoom:
		return len(p.Payload) == 0
	case RotateInvite:
		return len(p.Payload) == 16 && requestID(p.Payload) != (requestID{})
	}
	return false
}

func (s *Server) allowHandshake(now time.Time, addr netip.Addr, size int) bool {
	if !s.handshakes.allow(now, size, 128, 128<<10) {
		return false
	}
	addr = addr.Unmap()
	b := s.source[addr]
	if b == nil {
		if len(s.source) == maxSourceBuckets {
			return false
		}
		b = &bucket{}
		s.source[addr] = b
	}
	return b.allow(now, size, 8, 8192)
}

func (s *Server) cookie(now time.Time, addr netip.AddrPort, kind Kind, body []byte) [TagSize]byte {
	data := make([]byte, 8, 8+len(body)+64)
	be.PutUint64(data, uint64(now.UnixNano()/int64(cookiePeriod)))
	data = append(data, byte(kind))
	data = append(data, body...)
	data = append(data, addr.String()...)
	return mac(s.secret, data)
}

func handshakeSize(kind Kind) int {
	switch kind {
	case Create:
		return 32
	case Join:
		return 56
	case Resume:
		return 60
	}
	return 0
}

func handshakeError(addr netip.AddrPort, seq uint64, id requestID, code ErrorCode, auth Credential, cookie []byte) []outbound {
	b := append(append([]byte{}, id[:]...), byte(code))
	b = append(b, cookie...)
	response, _ := Encode(Packet{Kind: Error, Channel: ControlChannel, Seq: seq, Payload: b}, auth)
	return []outbound{{addr, response}}
}

func (s *Server) handshake(raw []byte, p Packet, addr netip.AddrPort, now time.Time) []outbound {
	if len(p.Payload) != handshakeSize(p.Kind) || p.SrcPeer != 0 || p.DstPeer != 0 {
		s.stats.Malformed++
		return nil
	}
	key := controlKey{kind: p.Kind, id: requestID(p.Payload[:16])}
	if key.id == (requestID{}) {
		s.stats.Malformed++
		return nil
	}
	if !s.allowHandshake(now, addr.Addr(), len(raw)) {
		s.stats.Limited++
		return nil
	}
	errReply := func(code ErrorCode, auth Credential, cookie []byte) []outbound {
		return handshakeError(addr, p.Seq, key.id, code, auth, cookie)
	}

	var r *Room
	var m *Member
	var epoch uint64
	credential := s.cfg.Admin
	end := len(p.Payload) - TagSize
	if p.Kind != Create {
		key.room = RoomID(p.Payload[16:32])
		epoch = be.Uint64(p.Payload[32:40])
		r = s.rooms[key.room]
		if r == nil || r.epoch != epoch {
			s.stats.Unroutable++
			return errReply(CodeRoomMissing, Credential{}, nil)
		}
		if p.Kind == Join {
			credential = r.join
		} else {
			key.peer = be.Uint32(p.Payload[40:44])
			m = r.members[key.peer]
			if m == nil {
				s.stats.Expired++
				return errReply(CodeExpired, Credential{}, nil)
			}
			credential = m.resume
		}
	}
	if old, ok := s.cache[key]; ok && now.Before(old.until) {
		if old.addr == addr && verify(raw, old.auth) && old.member.generation == old.generation &&
			old.member.room.members[old.member.id] == old.member && old.member.addr == addr &&
			now.Before(old.member.lastSeen.Add(s.cfg.IdleTimeout)) && now.Before(old.member.room.expires) {
			return []outbound{{addr, old.raw}}
		}
		s.stats.Replay++
		return nil
	}
	auth, reply := derive(credential, "request/client"), derive(credential, "request/server")
	if !verify(raw, auth) {
		s.stats.Unauthorized++
		return errReply(CodeUnauthorized, Credential{}, nil)
	}
	cookie := s.cookie(now, addr, p.Kind, p.Payload[:end])
	previous := s.cookie(now.Add(-cookiePeriod), addr, p.Kind, p.Payload[:end])
	if !hmac.Equal(cookie[:], p.Payload[end:]) && !hmac.Equal(previous[:], p.Payload[end:]) {
		return errReply(CodeCookie, reply, cookie[:])
	}
	if attached := s.byAddr[addr]; attached != nil && attached != m {
		return errReply(CodeInvalid, reply, nil)
	}
	if len(s.cache) >= maxCachedRequests {
		s.stats.Limited++
		return errReply(CodeRateLimited, reply, nil)
	}
	switch p.Kind {
	case Create:
		if len(s.rooms) >= s.cfg.MaxRooms || s.members >= s.cfg.MaxMembers {
			s.stats.Limited++
			return errReply(CodeRoomFull, reply, nil)
		}
		id := RoomID(randomID())
		for s.rooms[id] != nil {
			id = RoomID(randomID())
		}
		r = &Room{id: id, epoch: randomEpoch(), expires: now.Add(s.cfg.RoomTTL), nextPeer: hostPeerID, members: make(map[uint32]*Member)}
		r.rotate(now, s.cfg.InviteTTL)
		s.rooms[id] = r
		m = r.add(addr, now)
		s.members++
		s.stats.Created++
	case Join:
		if !now.Before(r.expires) || !now.Before(r.inviteExpires) {
			s.stats.Expired++
			return errReply(CodeExpired, reply, nil)
		}
		if len(r.members) >= s.cfg.RoomCapacity || s.members >= s.cfg.MaxMembers || r.nextPeer == 0 {
			s.stats.Limited++
			return errReply(CodeRoomFull, reply, nil)
		}
		m = r.add(addr, now)
		s.members++
		s.stats.Joined++
	case Resume:
		if !now.Before(r.expires) || !now.Before(m.lastSeen.Add(s.cfg.IdleTimeout+s.cfg.ResumeGrace)) || m.generation == ^uint32(0) {
			s.stats.Expired++
			return errReply(CodeExpired, reply, nil)
		}
		if m.addr.IsValid() {
			delete(s.byAddr, m.addr)
		}
		m.bind(addr, now)
		s.stats.Resumed++
	}
	s.byAddr[addr] = m
	response, _ := Encode(Packet{Kind: OK, Channel: ControlChannel, DstPeer: m.id, Seq: p.Seq, Payload: m.session().body(key.id)}, reply)
	s.cache[key] = controlResult{now.Add(requestTTL), m, addr, m.generation, auth, response}
	return []outbound{{addr, response}}
}

func (s *Server) rotate(m *Member, p Packet, now time.Time) []outbound {
	id := requestID(p.Payload)
	replyErr := func(code ErrorCode) []outbound {
		return []outbound{m.packet(Error, ControlChannel, 0, append(append([]byte{}, id[:]...), byte(code)))}
	}
	if m.id != hostPeerID {
		s.stats.Unauthorized++
		return replyErr(CodeUnauthorized)
	}
	key := controlKey{kind: RotateInvite, id: id, room: m.room.id, peer: m.id}
	if old, ok := s.cache[key]; ok && now.Before(old.until) {
		if old.generation != m.generation {
			return replyErr(CodeInvalid)
		}
		return []outbound{m.packet(OK, ControlChannel, 0, old.raw[HeaderSize:len(old.raw)-TagSize])}
	}
	if len(s.cache) >= maxCachedRequests {
		s.stats.Limited++
		return replyErr(CodeRateLimited)
	}
	m.room.rotate(now, s.cfg.InviteTTL)
	s.stats.Rotated++
	body := make([]byte, rotateSize)
	copy(body, id[:])
	copy(body[16:], m.room.join[:])
	be.PutUint64(body[48:], uint64(m.room.inviteExpires.Unix()))
	response := m.packet(OK, ControlChannel, 0, body)
	s.cache[key] = controlResult{until: now.Add(requestTTL), member: m, addr: m.addr, generation: m.generation, raw: response.raw}
	return []outbound{response}
}

func (s *Server) removeRoom(r *Room, reason ErrorCode, now time.Time) []outbound {
	var out []outbound
	for _, m := range r.members {
		if m.addr.IsValid() {
			if now.Before(m.lastSeen.Add(s.cfg.IdleTimeout)) {
				out = append(out, m.packet(CloseRoom, ControlChannel, 0, []byte{byte(reason)}))
			}
			delete(s.byAddr, m.addr)
		}
		delete(r.members, m.id)
		s.members--
	}
	delete(s.rooms, r.id)
	return out
}

func (s *Server) removeMember(m *Member, now time.Time) []outbound {
	delete(m.room.members, m.id)
	delete(s.byAddr, m.addr)
	s.members--
	host := m.room.members[hostPeerID]
	if host == nil || !host.addr.IsValid() || !now.Before(host.lastSeen.Add(s.cfg.IdleTimeout)) {
		return nil
	}
	body := make([]byte, 4)
	be.PutUint32(body, m.id)
	return []outbound{host.packet(PeerGone, ControlChannel, 0, body)}
}

func (s *Server) cleanup(now time.Time) []outbound {
	if now.Before(s.nextCleanup) {
		return nil
	}
	s.nextCleanup = now.Add(time.Second)
	var out []outbound
	for _, r := range s.rooms {
		host := r.members[hostPeerID]
		if !now.Before(r.expires) || !now.Before(host.lastSeen.Add(s.cfg.IdleTimeout+s.cfg.ResumeGrace)) {
			s.stats.Expired++
			out = append(out, s.removeRoom(r, CodeExpired, now)...)
			continue
		}
		for _, m := range r.members {
			if m.addr.IsValid() && !now.Before(m.lastSeen.Add(s.cfg.IdleTimeout)) {
				delete(s.byAddr, m.addr)
				m.addr = netip.AddrPort{}
			}
			if m.id != hostPeerID && !now.Before(m.lastSeen.Add(s.cfg.IdleTimeout+s.cfg.ResumeGrace)) {
				s.stats.Expired++
				out = append(out, s.removeMember(m, now)...)
			}
		}
	}
	for key, entry := range s.cache {
		if !now.Before(entry.until) {
			delete(s.cache, key)
		}
	}
	for addr, b := range s.source {
		if now.Sub(b.last) > cookiePeriod {
			delete(s.source, addr)
		}
	}
	return out
}
