package relay

import (
	"civlink/core/icv6frame"
	"civlink/core/netx"
	"context"
	"errors"
	"fmt"
	"math/rand"
	"net"
	"net/netip"
	"sync"
	"time"
)

var ErrClosed = errors.New("CVLR v2: client closed")

// handshakeBudget bounds a CREATE/JOIN/RESUME when the caller's context has
// no deadline: candidates are retried in rounds within this budget.
const handshakeBudget = 10 * time.Second

type ClientConfig struct {
	Endpoint                  string
	Admin                     Credential
	Invite                    *Invite
	NICSelection              netx.NICSelection
	Heartbeat, ReconnectAfter time.Duration
	requirePublic             bool
}

// SocketDiagnostics describes the actual Go UDP leg. A pinned association
// records its selected source and interface, and drops before CVLR decoding.
type SocketDiagnostics struct {
	Remote            netip.AddrPort
	Source            netip.Addr
	InterfaceIndex    uint32
	IngressDropped    uint64
	IngressReadErrors uint64
	GameSendErrors    uint64
	LastGameSendError string
}

type ClientStats struct {
	Socket                                                                        SocketDiagnostics
	Connected                                                                     bool
	PeerID, HostPeerID, Generation                                                uint32
	Sent, Received, Invalid, Replay, QueueDropped, ReassemblyExpired, Reconnected uint64
	RTT                                                                           time.Duration
	Queued                                                                        int
}

type Datagram struct {
	SrcPeer uint32
	Channel byte
	Payload []byte
}

type delivery struct {
	data          Datagram
	local, remote uint32
}

type sourceState struct {
	generation uint32
	completed  replay
	lastSeq    uint64
	gone       bool
}

type attempt struct {
	kind              Kind
	id                requestID
	identity          Session
	credential        Credential
	socket            *clientSocket
	started           time.Time
	request, response Credential
	body              []byte
	// candidates are the other UDP sockets opened for the remaining resolved
	// addresses while the handshake is still unconfirmed. Rotation moves the
	// active socket to the next candidate without closing the others, so a
	// slow but reachable address is retried until the overall deadline. Once
	// a valid cookie or a verified answer arrives the other candidates are
	// closed and the confirmed socket/endpoint is kept for the whole request.
	candidates []*clientSocket
	// confirmed is set once a response authenticates on the active socket;
	// from then on the request must come from that same source endpoint.
	confirmed bool
}

type Client struct {
	cfg         ClientConfig
	ctx         context.Context
	cancel      context.CancelFunc
	op          sync.Mutex
	mu          sync.Mutex
	wg          sync.WaitGroup
	socket      *clientSocket
	state       Session
	tx, rx      Credential
	txSeq       uint64
	rxSeq       replay
	msgID       uint32
	lastPong    time.Time
	reassembly  *icv6frame.Reassembler
	sources     map[uint32]*sourceState
	inbox       chan delivery
	gone        chan uint32
	pending     *attempt // guarded by op
	rotateID    requestID
	rotateUntil time.Time
	rotateReply chan Packet // guarded by mu
	stats       ClientStats
	terminal    error
}

// Dial validates configuration and starts maintenance. The first CREATE, JOIN,
// or RESUME resolves the relay and opens the UDP association.
func Dial(ctx context.Context, cfg ClientConfig) (*Client, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if cfg.Invite != nil {
		i := *cfg.Invite
		if err := i.validate(time.Now(), true); err != nil {
			return nil, err
		}
		if cfg.Endpoint == "" {
			cfg.Endpoint = i.RelayEndpoint
		}
		if cfg.Endpoint != i.RelayEndpoint {
			return nil, ErrInvite
		}
		cfg.Invite, cfg.requirePublic = &i, true
	}
	if !validEndpoint(cfg.Endpoint, false) {
		return nil, errors.New("CVLR v2: valid relay host and port required")
	}
	if cfg.Heartbeat <= 0 {
		cfg.Heartbeat = 5 * time.Second
	}
	if cfg.ReconnectAfter <= 0 {
		cfg.ReconnectAfter = 3 * cfg.Heartbeat
	}
	if cfg.ReconnectAfter <= cfg.Heartbeat {
		return nil, errors.New("CVLR v2: reconnect interval must exceed heartbeat interval")
	}
	ctx, cancel := context.WithCancel(ctx)
	c := &Client{
		cfg: cfg, ctx: ctx, cancel: cancel,
		inbox: make(chan delivery, 128), gone: make(chan uint32, 32),
	}
	c.wg.Add(1)
	go c.maintenance()
	return c, nil
}

func (c *Client) CreateRoom(ctx context.Context) (Session, error) {
	if c.cfg.Admin == (Credential{}) {
		return Session{}, CodeUnauthorized
	}
	return c.establish(ctx, Create, Session{}, c.cfg.Admin)
}

func (c *Client) JoinRoom(ctx context.Context, i Invite) (Session, error) {
	if c.cfg.Invite != nil && i == (Invite{}) {
		i = *c.cfg.Invite
	}
	if i.RelayEndpoint != c.cfg.Endpoint || c.cfg.Invite != nil && i.RelayProfile != c.cfg.Invite.RelayProfile {
		return Session{}, ErrInvite
	}
	if err := i.validate(time.Now(), c.cfg.requirePublic); err != nil {
		return Session{}, err
	}
	return c.establish(ctx, Join, Session{RoomID: i.RoomID, RoomEpoch: i.RoomEpoch}, i.JoinCapability)
}

// Resume opens a fresh local UDP socket for the current identity. A new
// Client can call ResumeSession with an existing Session after a local restart.
func (c *Client) Resume(ctx context.Context) (Session, error) {
	c.mu.Lock()
	state := c.state
	c.mu.Unlock()
	return c.ResumeSession(ctx, state)
}

func (c *Client) ResumeSession(ctx context.Context, state Session) (Session, error) {
	if state.PeerID == 0 || state.RoomID == (RoomID{}) || state.RoomEpoch == 0 || state.ResumeCapability == (Credential{}) {
		return Session{}, CodeInvalid
	}
	return c.establish(ctx, Resume, state, state.ResumeCapability)
}

func (c *Client) establish(ctx context.Context, kind Kind, identity Session, credential Credential) (Session, error) {
	c.op.Lock()
	defer c.op.Unlock()
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(c.ctx, cancel)
	defer cancel()
	defer stop()
	c.mu.Lock()
	current := c.state
	if err := c.statusLocked(); err != nil {
		c.mu.Unlock()
		return Session{}, err
	}
	if current.PeerID != 0 && (kind != Resume || current != identity) {
		c.mu.Unlock()
		return Session{}, CodeInvalid
	}
	if kind == Resume && c.stats.Connected {
		c.stats.Connected = false
		c.discardLocked()
	}
	c.mu.Unlock()
	if ctx.Err() != nil {
		return Session{}, ctx.Err()
	}
	a := c.pending
	if a != nil && (a.kind != kind || a.identity != identity || a.credential != credential || time.Since(a.started) >= requestTTL) {
		a.socket.Close()
		c.pending, a = nil, nil
	}
	if a == nil {
		s, err := openSocket(ctx, c.cfg)
		if err != nil {
			return Session{}, err
		}
		id := requestID(randomID())
		body := make([]byte, handshakeSize(kind))
		copy(body, id[:])
		if kind != Create {
			copy(body[16:], identity.RoomID[:])
			be.PutUint64(body[32:], identity.RoomEpoch)
		}
		if kind == Resume {
			be.PutUint32(body[40:], identity.PeerID)
		}
		a = &attempt{kind: kind, id: id, identity: identity, credential: credential, socket: s, started: time.Now(), request: derive(credential, "request/client"), response: derive(credential, "request/server"), body: body}
		c.pending = a
	}
	state, err := a.exchange(ctx)
	if err != nil {
		var code ErrorCode
		if errors.As(err, &code) {
			if code != CodeRateLimited {
				a.socket.Close()
				c.pending = nil
			}
		} else if ctx.Err() == nil {
			a.socket.Close()
			c.pending = nil
		}
		return Session{}, fmt.Errorf("CVLR v2 handshake with %s: %w", a.socket.remote, err)
	}
	c.pending = nil
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.statusLocked(); err != nil {
		a.socket.Close()
		return Session{}, err
	}
	if kind == Resume {
		c.stats.Reconnected++
	}
	if c.socket != nil {
		c.socket.Close()
	}
	c.socket, c.state = a.socket, state
	c.tx = derive(state.ResumeCapability, "member/client")
	c.rx = derive(state.ResumeCapability, "member/server")
	c.txSeq, c.rxSeq, c.msgID = 0, replay{}, 0
	c.lastPong = time.Now()
	c.stats.Connected = true
	c.stats.PeerID, c.stats.HostPeerID, c.stats.Generation = state.PeerID, state.HostPeerID, state.Generation
	c.rotateID, c.rotateUntil = requestID{}, time.Time{}
	c.discardLocked()
	c.wg.Add(1)
	go c.readLoop(a.socket)
	return state, nil
}

// closeCandidates closes every socket the attempt opened apart from the one
// kept as a.socket. After a confirmed response the confirmed socket is the
// only one left; on failure everything is closed.
func (a *attempt) closeCandidates() {
	for _, s := range a.candidates {
		if s != nil && s != a.socket {
			s.Close()
		}
	}
	a.candidates = nil
}

// openCandidates opens one UDP socket per remaining resolved address (with
// the same port, public filter and pinned NIC as the active socket) so all of
// them can be tried while no response has been verified yet.
func (a *attempt) openCandidates(ctx context.Context) {
	sock := a.socket
	for len(sock.remaining) > 0 {
		target := sock.remaining[0]
		sock.remaining = sock.remaining[1:]
		next, err := openSocketForTargets(ctx, []netip.Addr{target}, sock.remote.Port(), sock.requirePublic, sock.nic)
		if err != nil {
			continue
		}
		next.remaining = nil
		a.candidates = append(a.candidates, next)
	}
	// Keep the original socket's remaining list empty: candidates are owned by
	// the attempt now.
	sock.remaining = nil
}

// rotate moves the active socket to the next candidate that has not been
// tried since the last full round. It refuses after a response authenticated:
// by then the server has bound the request to this source endpoint and the
// request must keep using it. It returns false when no other candidate is
// available; the caller should then wait for the current socket or the
// overall deadline.
func (a *attempt) rotate() bool {
	if a.confirmed {
		return false
	}
	if len(a.candidates) == 0 {
		return false
	}
	next := a.candidates[0]
	a.candidates = append(a.candidates[1:], a.socket)
	a.socket = next
	return true
}

func (a *attempt) exchange(ctx context.Context) (Session, error) {
	buf := make([]byte, 65536)
	// Try every resolved address; a slow or unreachable one does not discard
	// the others. Each candidate gets a 250 ms listening slice per round and
	// the rounds repeat until the caller's context deadline (or a bounded
	// overall budget when the caller gave none).
	a.openCandidates(ctx)
	defer a.closeCandidates()
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(handshakeBudget)
	}
	for {
		if err := ctx.Err(); err != nil {
			return Session{}, err
		}
		if !time.Now().Before(deadline) {
			return Session{}, context.DeadlineExceeded
		}
		slice := time.Now().Add(250 * time.Millisecond)
		if deadline.Before(slice) {
			slice = deadline
		}
		raw, _ := Encode(Packet{Kind: a.kind, Channel: ControlChannel, Seq: 1, Payload: a.body}, a.request)
		_ = a.socket.SetDeadline(slice)
		if _, err := a.socket.write(raw); err != nil {
			if a.rotate() {
				continue
			}
			return Session{}, err
		}
		challenge, rotate := false, false
		for !challenge && !rotate {
			n, from, err := a.socket.read(buf)
			if err != nil {
				if e, ok := err.(net.Error); ok && e.Timeout() {
					rotate = true
					break
				}
				if a.rotate() {
					rotate = true
					break
				}
				return Session{}, err
			}
			if from.AddrPort() != a.socket.remote {
				continue
			}
			p, err := parse(buf[:n])
			if err != nil || p.SrcPeer != 0 || p.Seq != 1 || len(p.Payload) < 16 || requestID(p.Payload[:16]) != a.id {
				continue
			}
			authenticated := verify(buf[:n], a.response)
			if p.Kind == Error && p.DstPeer == 0 && len(p.Payload) >= 17 {
				code := ErrorCode(p.Payload[16])
				if code == CodeCookie && authenticated && len(p.Payload) == 17+TagSize {
					// The cookie challenge is bound to this source endpoint
					// and the request ID; keep this socket from now on.
					a.confirmed = true
					a.closeCandidates()
					copy(a.body[len(a.body)-TagSize:], p.Payload[17:])
					challenge = true
					continue
				}
				if len(p.Payload) == 17 && (authenticated || advisoryError(code) && verify(buf[:n], Credential{})) {
					return Session{}, code
				}
			}
			if !authenticated || p.Kind != OK {
				continue
			}
			state, err := decodeState(p.Payload)
			if err != nil || p.DstPeer != state.PeerID || !a.matches(state) {
				return Session{}, ErrWire
			}
			a.confirmed = true
			a.closeCandidates()
			_ = a.socket.SetDeadline(time.Time{})
			return state, nil
		}
		if rotate && !a.rotate() {
			// rotate already cycles to the next candidate; when it refuses
			// (no candidates or confirmed), fall through to the loop head
			// which re-checks the overall deadline and retries the same
			// socket. A single-candidate handshake therefore behaves as a
			// plain 250 ms poll loop until the deadline.
		}
	}
}
func advisoryError(code ErrorCode) bool {
	return code == CodeUnauthorized || code == CodeRoomMissing || code == CodeExpired || code == CodeVersion
}

func (a *attempt) matches(s Session) bool {
	switch a.kind {
	case Create:
		return s.PeerID == s.HostPeerID && s.Generation == 1 && s.JoinCapability != (Credential{})
	case Join:
		return s.RoomID == a.identity.RoomID && s.RoomEpoch == a.identity.RoomEpoch &&
			s.PeerID != s.HostPeerID && s.Generation == 1 && s.JoinCapability == (Credential{})
	case Resume:
		return s.RoomID == a.identity.RoomID && s.RoomEpoch == a.identity.RoomEpoch &&
			s.PeerID == a.identity.PeerID && s.HostPeerID == a.identity.HostPeerID &&
			s.Generation > a.identity.Generation && s.ResumeCapability != a.credential
	}
	return false
}

func (c *Client) statusLocked() error {
	if c.terminal != nil {
		return c.terminal
	}
	if c.ctx.Err() != nil {
		return ErrClosed
	}
	return nil
}

func (c *Client) discardLocked() {
	if c.reassembly != nil {
		c.stats.ReassemblyExpired += uint64(c.reassembly.ExpiredTotal())
	}
	c.reassembly = icv6frame.NewReassemblerWithPeerLimit(3*time.Second, 16)
	c.sources = make(map[uint32]*sourceState)
	for len(c.inbox) != 0 {
		select {
		case <-c.inbox:
		default:
		}
	}
	for len(c.gone) != 0 {
		select {
		case <-c.gone:
		default:
		}
	}
}

func (c *Client) sendLocked(kind Kind, channel byte, dst uint32, body []byte) error {
	if err := c.statusLocked(); err != nil {
		return err
	}
	if !c.stats.Connected {
		return CodeOffline
	}
	c.txSeq++
	raw, err := Encode(Packet{Kind: kind, Channel: channel, SrcPeer: c.state.PeerID, DstPeer: dst, Seq: c.txSeq, Payload: body}, c.tx)
	if err != nil {
		return err
	}
	_ = c.socket.SetWriteDeadline(time.Now().Add(5 * time.Millisecond))
	if _, err := c.socket.write(raw); err != nil {
		return err
	}
	if kind == Data {
		c.stats.Sent++
	}
	return nil
}

// SendICV6 sends a single game datagram as independent, unretransmitted fragments.
func (c *Client) SendICV6(dstPeer uint32, channel byte, payload []byte) error {
	if len(payload) > icv6frame.MaxICV6Datagram {
		return icv6frame.ErrPayloadTooLarge
	}
	if len(payload) == 0 || channel > MaxChannel || dstPeer == 0 {
		return CodeInvalid
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.statusLocked(); err != nil {
		return err
	}
	if !c.stats.Connected {
		return CodeOffline
	}
	if dstPeer == c.state.PeerID || c.state.PeerID != c.state.HostPeerID && dstPeer != c.state.HostPeerID {
		return CodeInvalid
	}
	if c.msgID == ^uint32(0) {
		c.stats.Connected = false
		return CodeOffline
	}
	c.msgID++
	frames, err := icv6frame.FragmentInner(icv6frame.InnerKindData, channel, c.state.Generation, c.msgID, payload, FragmentPayload)
	if err != nil {
		return err
	}
	for _, frame := range frames {
		if err := c.sendLocked(Data, channel, dstPeer, frame); err != nil {
			return err
		}
	}
	return nil
}

func (c *Client) readLoop(socket *clientSocket) {
	defer c.wg.Done()
	buf := make([]byte, 65536)
	for {
		n, addr, err := socket.read(buf)
		c.mu.Lock()
		if socket != c.socket || c.ctx.Err() != nil {
			c.mu.Unlock()
			return
		}
		if err != nil {
			c.stats.Connected = false
			c.discardLocked()
			c.mu.Unlock()
			return
		}
		if addr.AddrPort() == socket.remote && c.stats.Connected {
			c.receiveLocked(buf[:n])
		}
		c.mu.Unlock()
	}
}

func (c *Client) receiveLocked(raw []byte) {
	p, err := Decode(raw, c.rx)
	if err != nil || p.DstPeer != c.state.PeerID || !c.validInbound(p) {
		c.stats.Invalid++
		return
	}
	if !c.rxSeq.accept(p.Seq) {
		c.stats.Replay++
		return
	}
	switch p.Kind {
	case Data:
		c.receiveDataLocked(p)
	case Pong:
		now := time.Now()
		c.lastPong = now
		rtt := now.Sub(time.Unix(0, int64(be.Uint64(p.Payload))))
		if rtt >= 0 && rtt <= c.cfg.ReconnectAfter {
			c.stats.RTT = rtt
		}
	case OK, Error:
		if c.rotateReply != nil && requestID(p.Payload[:16]) == c.rotateID {
			p.Payload = append([]byte(nil), p.Payload...)
			select {
			case c.rotateReply <- p:
			default:
			}
		}
	case CloseRoom:
		c.terminal = ErrorCode(p.Payload[0])
		c.stats.Connected = false
		c.discardLocked()
		c.cancel()
		c.socket.Close()
	case PeerGone:
		peer := be.Uint32(p.Payload)
		state := c.sourceLocked(peer, p.Seq)
		state.gone = true
		c.reassembly.DropPeer(peer)
		select {
		case c.gone <- peer:
		default:
			c.stats.QueueDropped++
		}
	}
}

func (c *Client) validInbound(p Packet) bool {
	if p.Kind == Data {
		return p.SrcPeer != 0 && p.SrcPeer != c.state.PeerID &&
			(c.state.PeerID == c.state.HostPeerID || p.SrcPeer == c.state.HostPeerID) && validFragment(p.Payload, p.Channel)
	}
	if p.SrcPeer != 0 {
		return false
	}
	switch p.Kind {
	case Pong:
		return len(p.Payload) == 8
	case CloseRoom:
		return len(p.Payload) == 1 && p.Payload[0] == byte(CodeExpired)
	case PeerGone:
		return len(p.Payload) == 4 && be.Uint32(p.Payload) > hostPeerID && c.state.PeerID == c.state.HostPeerID
	case OK:
		return len(p.Payload) == rotateSize
	case Error:
		return len(p.Payload) == 17
	}
	return false
}

func (c *Client) sourceLocked(peer uint32, seq uint64) *sourceState {
	s := c.sources[peer]
	if s == nil {
		// At most 16 live members and one previously seen source per
		// outstanding sequence in the receiver window.
		if len(c.sources) >= 272 {
			for id, old := range c.sources {
				if old.lastSeq <= c.rxSeq.high && c.rxSeq.high-old.lastSeq >= 256 {
					delete(c.sources, id)
					c.reassembly.DropPeer(id)
				}
			}
		}
		s = &sourceState{}
		c.sources[peer] = s
	}
	s.lastSeq = max(seq, s.lastSeq)
	return s
}

func (c *Client) receiveDataLocked(p Packet) {
	s := c.sourceLocked(p.SrcPeer, p.Seq)
	generation, msgID := be.Uint32(p.Payload[18:22]), uint64(be.Uint32(p.Payload[10:14]))
	if s.gone || generation < s.generation {
		c.stats.Replay++
		return
	}
	if generation > s.generation {
		c.reassembly.DropPeer(p.SrcPeer)
		*s = sourceState{generation: generation, lastSeq: s.lastSeq}
	}
	if msgID <= s.completed.high && (s.completed.high-msgID >= 256 || s.completed.seen[msgID%256] == msgID) {
		c.stats.Replay++
		return
	}
	r, err := c.reassembly.Add(p.SrcPeer, p.Payload)
	if err != nil {
		c.stats.Invalid++
		return
	}
	if r.Ready && s.completed.accept(msgID) {
		c.stats.Received++
		item := delivery{Datagram{p.SrcPeer, p.Channel, r.Payload}, c.state.Generation, generation}
		select {
		case c.inbox <- item:
		default:
			c.stats.QueueDropped++
		}
	}
}

// RecvICV6 waits for a complete datagram or cancellation. Exactly one receiver
// obtains each datagram. Messages queued by retired associations are discarded.
func (c *Client) RecvICV6(ctx context.Context) (Datagram, error) {
	for {
		select {
		case <-ctx.Done():
			return Datagram{}, ctx.Err()
		case <-c.ctx.Done():
			c.mu.Lock()
			err := c.statusLocked()
			c.mu.Unlock()
			return Datagram{}, err
		case item := <-c.inbox:
			c.mu.Lock()
			source := c.sources[item.data.SrcPeer]
			ok := c.statusLocked() == nil && c.stats.Connected && c.state.Generation == item.local &&
				source != nil && !source.gone && source.generation == item.remote
			c.mu.Unlock()
			if ok {
				return item.data, nil
			}
		}
	}
}

// PeerGone reports permanently removed guests to the room host. Done signals shutdown.
func (c *Client) PeerGone() <-chan uint32 { return c.gone }
func (c *Client) Done() <-chan struct{}   { return c.ctx.Done() }

func (c *Client) Snapshot() ClientStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.stats
	s.Connected = s.Connected && c.statusLocked() == nil
	s.Queued = len(c.inbox)
	if socket := c.socket; socket != nil {
		s.Socket.Remote = socket.remote
		if socket.pinned != nil {
			_, s.Socket.IngressDropped, s.Socket.IngressReadErrors = socket.pinned.Stats()
			s.Socket.Source, s.Socket.InterfaceIndex = socket.nic.IPv4, socket.nic.IfIndex4
			if socket.remote.Addr().Is6() {
				s.Socket.Source, s.Socket.InterfaceIndex = socket.nic.IPv6, socket.nic.IfIndex6
			}
		}
	}
	if c.reassembly != nil {
		s.ReassemblyExpired += uint64(c.reassembly.ExpiredTotal())
	}
	return s
}

// forwardICV6 records pipe-to-network failures while preserving best-effort
// delivery of subsequent game datagrams.
func (c *Client) forwardICV6(f ICRLFrame) {
	if err := c.SendICV6(f.Peer, f.Channel, f.Payload); err != nil {
		c.mu.Lock()
		c.stats.Socket.GameSendErrors++
		c.stats.Socket.LastGameSendError = err.Error()
		c.mu.Unlock()
	}
}

func (c *Client) maintenance() {
	defer c.wg.Done()
	delay := c.cfg.Heartbeat
	backoff := 500 * time.Millisecond
	timer := time.NewTimer(delay)
	defer timer.Stop()
	for {
		select {
		case <-c.ctx.Done():
			c.mu.Lock()
			if c.socket != nil {
				c.socket.Close()
			}
			c.mu.Unlock()
			return
		case <-timer.C:
		}
		c.mu.Lock()
		now := time.Now()
		if c.reassembly != nil {
			c.reassembly.SweepExpired(now)
		}
		reconnect := c.state.PeerID != 0 && (!c.stats.Connected || now.Sub(c.lastPong) >= c.cfg.ReconnectAfter)
		if c.stats.Connected && !reconnect {
			var payload [8]byte
			be.PutUint64(payload[:], uint64(now.UnixNano()))
			_ = c.sendLocked(Ping, ControlChannel, 0, payload[:])
		}
		c.mu.Unlock()
		delay = c.cfg.Heartbeat
		if reconnect {
			ctx, cancel := context.WithTimeout(c.ctx, 1500*time.Millisecond)
			_, err := c.Resume(ctx)
			cancel()
			var code ErrorCode
			if errors.As(err, &code) && (code == CodeExpired || code == CodeRoomMissing || code == CodeUnauthorized) {
				c.mu.Lock()
				c.terminal = code
				c.cancel()
				c.mu.Unlock()
			}
			if err != nil {
				delay = backoff
				backoff = min(backoff*2, 8*time.Second)
			} else {
				backoff = 500 * time.Millisecond
			}
		}
		timer.Reset(delay - delay/8 + time.Duration(rand.Int63n(int64(delay/4)+1)))
	}
}
