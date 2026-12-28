package bridge

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"civlink/core/netx"
)

// BridgeStats is a point-in-time snapshot of Bridge counters.
type BridgeStats struct {
	SentDirectData          uint64
	SentRelayData           uint64
	SentDirectSignal        uint64
	SentRelaySignal         uint64
	RecvTunnelData          uint64
	DeliveredToDLL          uint64
	OversizeRejected        uint64
	MalformedFrames         uint64
	ReassemblyTimeouts      uint64
	DroppedNoTarget         uint64
	DroppedUnverifiedDirect uint64
	PunchProbesSent         uint64
	PunchAcksSent           uint64
	STUNResponses           uint64
	WANReadErrors           uint64
}

// PeerInfo describes one remote Bridge known to this Bridge.
type PeerInfo struct {
	PeerID      uint32
	DirectAddr  string
	DirectReady bool
	Candidates  int
}

type remotePeer struct {
	id             uint32
	candidates     []*net.UDPAddr
	directAddr     *net.UDPAddr
	lastDirectSeen time.Time
	punchNonce     uint64
}

type hostRoute struct {
	peerID      uint32
	conn        *net.UDPConn
	lastActive  atomic.Int64
	lastDiscIdx atomic.Int32
}

// Bridge is one out-of-process ICV6 <-> CVLR/P2P bridge instance.
type Bridge struct {
	cfg       BridgeConfig
	sessionID uint32
	authKey   []byte
	relayAddr *net.UDPAddr

	reassem *Reassembler

	mu              sync.Mutex
	peers           map[uint32]*remotePeer
	routes          map[uint32]*hostRoute
	localGameAddr   *net.UDPAddr
	localDiscAddr   [ClientDiscPortCount]*net.UDPAddr
	reflexive       *net.UDPAddr
	stunPending     map[[12]byte]time.Time
	lastRelayAck    time.Time
	hostGameTarget  *net.UDPAddr
	hostDiscTargets []*net.UDPAddr

	wan       *net.UDPConn
	wanPinned *netx.PinnedConn // non-nil when cfg.WANInterface pins the WAN socket
	dataConn  *net.UDPConn
	discConns []*net.UDPConn

	ctx          context.Context
	cancel       context.CancelFunc
	wg           sync.WaitGroup
	closeOnce    sync.Once
	closedCh     chan struct{}
	registeredCh chan struct{}
	regOnce      sync.Once
	signalKick   chan struct{}

	msgSeq atomic.Uint32
	cvSeq  atomic.Uint32

	stSentDirectData          atomic.Uint64
	stSentRelayData           atomic.Uint64
	stSentDirectSignal        atomic.Uint64
	stSentRelaySignal         atomic.Uint64
	stRecvTunnelData          atomic.Uint64
	stDeliveredToDLL          atomic.Uint64
	stOversizeRejected        atomic.Uint64
	stMalformedFrames         atomic.Uint64
	stDroppedNoTarget         atomic.Uint64
	stDroppedUnverifiedDirect atomic.Uint64
	stPunchProbesSent         atomic.Uint64
	stPunchAcksSent           atomic.Uint64
	stSTUNResponses           atomic.Uint64
	stWANReadErrors           atomic.Uint64
}

// NewBridge validates and prepares a Bridge. Start binds sockets and begins work.
func NewBridge(cfg BridgeConfig) (*Bridge, error) {
	if err := cfg.normalize(); err != nil {
		return nil, err
	}
	relayAddr, err := net.ResolveUDPAddr("udp", cfg.RelayAddr)
	if err != nil || relayAddr.Port <= 0 {
		return nil, fmt.Errorf("invalid RelayAddr %q: %v", cfg.RelayAddr, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	b := &Bridge{
		cfg:          cfg,
		sessionID:    uint32(randNonce64()) | 1,
		authKey:      roomAuthKey(cfg.RelayToken, cfg.Room),
		relayAddr:    relayAddr,
		reassem:      NewReassembler(cfg.ReassemblyTimeout),
		peers:        make(map[uint32]*remotePeer),
		routes:       make(map[uint32]*hostRoute),
		stunPending:  make(map[[12]byte]time.Time),
		ctx:          ctx,
		cancel:       cancel,
		closedCh:     make(chan struct{}),
		registeredCh: make(chan struct{}),
		signalKick:   make(chan struct{}, 4),
	}
	if cfg.Role == RoleHost {
		gt, err := net.ResolveUDPAddr("udp4", cfg.HostGameTarget)
		if err != nil || gt.Port <= 0 {
			cancel()
			return nil, fmt.Errorf("invalid HostGameTarget %q", cfg.HostGameTarget)
		}
		b.hostGameTarget = gt
		for _, s := range cfg.HostDiscTargets {
			dt, err := net.ResolveUDPAddr("udp4", s)
			if err != nil || dt.Port <= 0 {
				cancel()
				return nil, fmt.Errorf("invalid HostDiscTargets entry %q", s)
			}
			b.hostDiscTargets = append(b.hostDiscTargets, dt)
		}
	}
	return b, nil
}

// Start binds sockets, spawns background workers and (when RequireRelay) waits
// until the initial relay registration is acknowledged.
func (b *Bridge) Start() error {
	if b.cfg.WANInterface != nil {
		// 固定网卡：在所选网卡上绑定 WAN socket（设置单播出口 + pktinfo + 源地址）。
		// 失败直接报错，绝不回退到 auto。
		network := "udp4"
		var local *net.UDPAddr
		if b.cfg.WANInterface.HasIPv4() {
			network = "udp4"
			local = &net.UDPAddr{IP: net.IP(b.cfg.WANInterface.IPv4.AsSlice()), Port: 0}
		} else if b.cfg.WANInterface.HasIPv6() {
			network = "udp6"
			local = &net.UDPAddr{IP: net.IP(b.cfg.WANInterface.IPv6.AsSlice()), Port: 0}
		} else {
			return fmt.Errorf("固定网卡没有可用地址，无法建立 WAN socket")
		}
		pc, err := netx.ListenPinnedUDP(b.ctx, network, local, b.cfg.WANInterface)
		if err != nil {
			return fmt.Errorf("固定网卡 WAN socket 绑定失败：%w", err)
		}
		b.wanPinned = pc
		b.wan = pc.Conn()
	} else {
		wanAddr, err := net.ResolveUDPAddr("udp", b.cfg.WANBind)
		if err != nil {
			return fmt.Errorf("invalid WANBind: %w", err)
		}
		b.wan, err = net.ListenUDP("udp", wanAddr)
		if err != nil {
			return fmt.Errorf("bind WAN socket: %w", err)
		}
	}
	_ = b.wan.SetReadBuffer(4 << 20)
	_ = b.wan.SetWriteBuffer(2 << 20)
	var err error
	if b.cfg.Role == RoleClient {
		ip := net.ParseIP(b.cfg.DataBind)
		b.dataConn, err = net.ListenUDP("udp4", &net.UDPAddr{IP: ip, Port: int(b.cfg.DataPort)})
		if err != nil {
			b.wan.Close()
			return fmt.Errorf("bind bridge data port %d: %w", b.cfg.DataPort, err)
		}
		_ = b.dataConn.SetReadBuffer(4 << 20)
		b.discConns = make([]*net.UDPConn, 0, ClientDiscPortCount)
		for i := 0; i < ClientDiscPortCount; i++ {
			c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: ip, Port: int(b.cfg.DiscPortBase) + i})
			if err != nil {
				b.dataConn.Close()
				b.wan.Close()
				for j := 0; j < i; j++ {
					b.discConns[j].Close()
				}
				return fmt.Errorf("bind bridge discovery port %d: %w", int(b.cfg.DiscPortBase)+i, err)
			}
			_ = c.SetReadBuffer(1 << 20)
			b.discConns = append(b.discConns, c)
		}
	}

	b.wg.Add(2)
	go b.wanLoop()
	go b.maintenanceLoop()
	if b.cfg.Role == RoleClient {
		b.wg.Add(1 + len(b.discConns))
		go b.localLoop(b.dataConn, ChannelGame)
		for i, c := range b.discConns {
			go b.localLoop(c, ChannelDisc(i))
		}
	}

	b.sendRegister()
	b.sendSTUNQueries()
	b.kickSignal()
	if b.cfg.HolePunch {
		// Give maintenance loop an immediate kick to exchange candidates early.
		b.kickSignal()
	}

	if b.cfg.RequireRelay {
		timer := time.NewTimer(b.cfg.RegisterTimeout)
		defer timer.Stop()
		select {
		case <-b.registeredCh:
		case <-timer.C:
			_ = b.Close()
			return fmt.Errorf("CVLR relay registration timed out after %s (%s)", b.cfg.RegisterTimeout, b.cfg.RelayAddr)
		}
	}
	return nil
}

func (b *Bridge) writeWAN(buf []byte, to *net.UDPAddr) (int, error) {
	if b.wanPinned != nil {
		return b.wanPinned.WriteToPinned(buf, to)
	}
	return b.wan.WriteToUDP(buf, to)
}

// Close stops all sockets and background goroutines. Safe to call multiple times.
func (b *Bridge) Close() error {
	b.closeOnce.Do(func() {
		close(b.closedCh)
		b.cancel()
		if b.wan != nil {
			_ = b.wan.Close()
		}
		if b.dataConn != nil {
			_ = b.dataConn.Close()
		}
		for _, c := range b.discConns {
			_ = c.Close()
		}
		b.mu.Lock()
		for id, rt := range b.routes {
			_ = rt.conn.Close()
			delete(b.routes, id)
		}
		b.mu.Unlock()
		b.wg.Wait()
	})
	return nil
}

func (b *Bridge) Stats() BridgeStats {
	return BridgeStats{
		SentDirectData:          b.stSentDirectData.Load(),
		SentRelayData:           b.stSentRelayData.Load(),
		SentDirectSignal:        b.stSentDirectSignal.Load(),
		SentRelaySignal:         b.stSentRelaySignal.Load(),
		RecvTunnelData:          b.stRecvTunnelData.Load(),
		DeliveredToDLL:          b.stDeliveredToDLL.Load(),
		OversizeRejected:        b.stOversizeRejected.Load(),
		MalformedFrames:         b.stMalformedFrames.Load(),
		ReassemblyTimeouts:      uint64(b.reassem.ExpiredTotal()),
		DroppedNoTarget:         b.stDroppedNoTarget.Load(),
		DroppedUnverifiedDirect: b.stDroppedUnverifiedDirect.Load(),
		PunchProbesSent:         b.stPunchProbesSent.Load(),
		PunchAcksSent:           b.stPunchAcksSent.Load(),
		STUNResponses:           b.stSTUNResponses.Load(),
		WANReadErrors:           b.stWANReadErrors.Load(),
	}
}

func (b *Bridge) WANLocalAddr() *net.UDPAddr {
	if b.wan == nil {
		return nil
	}
	return b.wan.LocalAddr().(*net.UDPAddr)
}

func (b *Bridge) DataLocalAddr() *net.UDPAddr {
	if b.dataConn == nil {
		return nil
	}
	return b.dataConn.LocalAddr().(*net.UDPAddr)
}

func (b *Bridge) DiscLocalAddrs() []*net.UDPAddr {
	var out []*net.UDPAddr
	for _, c := range b.discConns {
		out = append(out, c.LocalAddr().(*net.UDPAddr))
	}
	return out
}

// ReflexiveAddr returns the last STUN-discovered public mapped address, if any.
func (b *Bridge) ReflexiveAddr() *net.UDPAddr {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.reflexive == nil {
		return nil
	}
	c := *b.reflexive
	return &c
}

// HostPeerLocalEndpoints returns peerID -> local 127.0.0.1:<port> socket used to
// forward that guest's traffic to host hookdll64.dll (Host Bridge only). Each
// guest maps to a distinct socket so host DLL's hp->ep never collides.
func (b *Bridge) HostPeerLocalEndpoints() map[uint32]string {
	out := make(map[uint32]string)
	b.mu.Lock()
	defer b.mu.Unlock()
	for id, rt := range b.routes {
		out[id] = rt.conn.LocalAddr().String()
	}
	return out
}

func (b *Bridge) PeersSnapshot() []PeerInfo {
	now := time.Now()
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]PeerInfo, 0, len(b.peers))
	for id, p := range b.peers {
		info := PeerInfo{PeerID: id, Candidates: len(p.candidates)}
		if p.directAddr != nil {
			info.DirectAddr = p.directAddr.String()
		}
		info.DirectReady = b.peerDirectReadyLocked(p, now)
		out = append(out, info)
	}
	return out
}

func (b *Bridge) peerDirectReadyLocked(p *remotePeer, now time.Time) bool {
	return b.cfg.HolePunch && p.directAddr != nil && now.Sub(p.lastDirectSeen) < b.cfg.DirectIdleTimeout
}

func (b *Bridge) kickSignal() {
	select {
	case b.signalKick <- struct{}{}:
	default:
	}
}

func (b *Bridge) localLoop(conn *net.UDPConn, channel byte) {
	defer b.wg.Done()
	buf := make([]byte, 65536) // full UDP capacity: never truncate a 4116B ICV6 datagram on read
	for {
		_ = conn.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
		n, from, err := conn.ReadFromUDP(buf)
		if err != nil {
			if b.ctx.Err() != nil {
				return
			}
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			return
		}
		if from == nil || !from.IP.IsLoopback() {
			continue
		}
		b.mu.Lock()
		if channel == ChannelGame {
			c := *from
			b.localGameAddr = &c
		} else {
			idx := int(channel - 1)
			if idx >= 0 && idx < ClientDiscPortCount {
				c := *from
				b.localDiscAddr[idx] = &c
			}
		}
		b.mu.Unlock()

		if n > MaxICV6Datagram {
			b.stOversizeRejected.Add(1)
			continue
		}
		if err := b.sendInnerToPeer(b.cfg.HostPeerID, InnerKindData, channel, buf[:n]); errors.Is(err, ErrPayloadTooLarge) {
			b.stOversizeRejected.Add(1)
		}
	}
}

func (b *Bridge) sendInnerToPeer(dstPeer uint32, kind byte, channel byte, payload []byte) error {
	msgID := b.msgSeq.Add(1) + uint32(b.sessionID)
	frames, err := FragmentInner(kind, channel, b.sessionID, msgID, payload, b.cfg.FragPayloadSize)
	if err != nil {
		return err
	}
	for _, f := range frames {
		if _, err := b.sendInnerFrame(dstPeer, f, kind == InnerKindSignal); err != nil {
			return err
		}
	}
	return nil
}

// sendInnerFrame sends one inner fragment frame either over a confirmed direct
// P2P path (preferred) or via the CVLR relay. A frame always takes exactly one
// path so peers never receive duplicate copies from relay+direct dual-send.
func (b *Bridge) sendInnerFrame(dstPeer uint32, frame []byte, isSignal bool) (bool, error) {
	now := time.Now()
	var directAddr *net.UDPAddr
	if dstPeer != 0 {
		b.mu.Lock()
		if p := b.peers[dstPeer]; p != nil && b.peerDirectReadyLocked(p, now) {
			c := *p.directAddr
			directAddr = &c
		}
		b.mu.Unlock()
	}
	cvSeq := b.cvSeq.Add(1)
	out, err := EncodeCVLR(CVLRKindData, b.cfg.Room, b.cfg.PeerID, dstPeer, cvSeq, frame)
	if err != nil {
		return false, err
	}
	if directAddr != nil {
		_, err = b.writeWAN(out, directAddr)
		if isSignal {
			if err == nil {
				b.stSentDirectSignal.Add(1)
			}
		} else if err == nil {
			b.stSentDirectData.Add(1)
		}
		return err == nil, err
	}
	_, err = b.writeWAN(out, b.relayAddr)
	if isSignal {
		if err == nil {
			b.stSentRelaySignal.Add(1)
		}
	} else if err == nil {
		b.stSentRelayData.Add(1)
	}
	return false, err
}

func (b *Bridge) wanLoop() {
	defer b.wg.Done()
	buf := make([]byte, 65536)
	for {
		_ = b.wan.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
		var n int
		var from *net.UDPAddr
		var err error
		if b.wanPinned != nil {
			// 固定网卡：校验入口索引与本地目的，丢弃错口/错目的的包。
			n, from, err = b.wanPinned.ReadFromPinned(buf)
		} else {
			n, from, err = b.wan.ReadFromUDP(buf)
		}
		if err != nil {
			if b.ctx.Err() != nil {
				return
			}
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			// Windows ICMP port-unreachable (WSAECONNRESET) from a stopped local
			// relay must never kill direct P2P traffic on this socket.
			b.stWANReadErrors.Add(1)
			time.Sleep(2 * time.Millisecond)
			continue
		}
		b.handleWANPacket(buf[:n], from)
	}
}

func (b *Bridge) handleWANPacket(pkt []byte, from *net.UDPAddr) {
	if len(pkt) < 4 || from == nil {
		return
	}
	if isSTUNMessage(pkt) {
		if binary.BigEndian.Uint16(pkt[0:2]) != stunTypeBindingResp {
			return
		}
		var txn [12]byte
		copy(txn[:], pkt[8:20])
		b.mu.Lock()
		_, pending := b.stunPending[txn]
		delete(b.stunPending, txn)
		b.mu.Unlock()
		if !pending {
			return
		}
		addr, err := parseSTUNResponse(pkt, txn)
		if err != nil {
			return
		}
		b.mu.Lock()
		b.reflexive = addr
		b.mu.Unlock()
		b.stSTUNResponses.Add(1)
		b.kickSignal()
		return
	}
	if string(pkt[0:4]) == punchMagic {
		p, err := parsePunch(pkt, b.cfg.Room, b.authKey)
		if err != nil || p.src == b.cfg.PeerID {
			if err != nil {
				b.stMalformedFrames.Add(1)
			}
			return
		}
		now := time.Now()
		b.mu.Lock()
		peer := b.getOrCreatePeerLocked(p.src)
		b.addCandidateLocked(peer, from)
		if p.typ == punchProbe || p.typ == punchAck {
			// A valid HMAC punch exchange from this source proves our NAT pinhole
			// for this peer is open in both directions (we answer probes at once).
			c := *from
			peer.directAddr = &c
			peer.lastDirectSeen = now
		}
		b.mu.Unlock()

		if p.typ == punchProbe {
			ack := buildPunch(punchAck, b.cfg.Room, b.cfg.PeerID, p.src, p.nonce, b.authKey)
			if _, err := b.writeWAN(ack, from); err == nil {
				b.stPunchAcksSent.Add(1)
			}
		}
		return
	}
	if string(pkt[0:4]) != CVLRMagic {
		return
	}
	p, err := DecodeCVLR(pkt)
	if err != nil {
		b.stMalformedFrames.Add(1)
		return
	}
	viaRelay := b.relayAddr != nil && from.String() == b.relayAddr.String()
	if p.Kind == CVLRKindRegisterOK || p.Kind == CVLRKindHeartbeatAck {
		if viaRelay && p.Room == b.cfg.Room && p.Src == b.cfg.PeerID && p.Dst == 0 {
			b.mu.Lock()
			b.lastRelayAck = time.Now()
			b.mu.Unlock()
			b.regOnce.Do(func() { close(b.registeredCh) })
		}
		return
	}
	if p.Kind == CVLRKindError {
		if viaRelay && len(p.Payload) == 1 && p.Payload[0] == CVLRErrUnregAddr {
			b.sendRegister()
		}
		return
	}
	if p.Kind != CVLRKindData {
		return
	}
	if p.Room != b.cfg.Room || (p.Dst != b.cfg.PeerID && p.Dst != 0) || p.Src == 0 || p.Src == b.cfg.PeerID {
		return
	}
	now := time.Now()
	if !viaRelay {
		// Direct UDP CVLR frames are only accepted from a peer endpoint already
		// learned via authenticated signal or confirmed punch.
		b.mu.Lock()
		peer := b.peers[p.Src]
		ok := peer != nil && b.peerKnownSourceLocked(peer, from)
		if ok {
			peer.lastDirectSeen = now
		}
		b.mu.Unlock()
		if !ok {
			b.stDroppedUnverifiedDirect.Add(1)
			return
		}
	}
	res, err := b.reassem.Add(p.Src, p.Payload)
	if err != nil {
		b.stMalformedFrames.Add(1)
		return
	}
	if res.Ready {
		b.handleInnerMessage(p.Src, res.InnerKind, res.Channel, res.Payload)
	}
}

func (b *Bridge) peerKnownSourceLocked(p *remotePeer, from *net.UDPAddr) bool {
	if p.directAddr != nil && p.directAddr.String() == from.String() {
		return true
	}
	for _, c := range p.candidates {
		if c.String() == from.String() {
			return true
		}
	}
	return false
}

func (b *Bridge) handleInnerMessage(fromPeer uint32, kind byte, channel byte, payload []byte) {
	switch kind {
	case InnerKindData:
		b.stRecvTunnelData.Add(1)
		if b.cfg.Role == RoleHost {
			rt := b.getOrCreateRoute(fromPeer)
			if rt == nil {
				return
			}
			var target *net.UDPAddr
			if channel == ChannelGame {
				target = b.hostGameTarget
			} else {
				idx := int(channel - 1)
				if idx >= 0 && idx < len(b.hostDiscTargets) {
					target = b.hostDiscTargets[idx]
					rt.lastDiscIdx.Store(int32(idx))
				}
			}
			if target == nil {
				b.stDroppedNoTarget.Add(1)
				return
			}
			rt.lastActive.Store(time.Now().UnixNano())
			if _, err := rt.conn.WriteToUDP(payload, target); err == nil {
				b.stDeliveredToDLL.Add(1)
			}
		} else if b.cfg.Role == RoleClient {
			b.mu.Lock()
			var sock *net.UDPConn
			var target *net.UDPAddr
			if channel == ChannelGame {
				sock = b.dataConn
				if b.localGameAddr != nil {
					c := *b.localGameAddr
					target = &c
				}
			} else {
				idx := int(channel - 1)
				if idx >= 0 && idx < len(b.discConns) {
					sock = b.discConns[idx]
					if b.localDiscAddr[idx] != nil {
						c := *b.localDiscAddr[idx]
						target = &c
					}
				}
			}
			b.mu.Unlock()
			if sock == nil || target == nil {
				b.stDroppedNoTarget.Add(1)
				return
			}
			if _, err := sock.WriteToUDP(payload, target); err == nil {
				b.stDeliveredToDLL.Add(1)
			}
		}
	case InnerKindSignal:
		cands := decodeCandidates(payload)
		if len(cands) == 0 {
			return
		}
		b.mu.Lock()
		peer := b.getOrCreatePeerLocked(fromPeer)
		peer.candidates = nil
		for _, c := range cands {
			cp := *c
			b.addCandidateLocked(peer, &cp)
		}
		b.mu.Unlock()
		if b.cfg.HolePunch {
			b.punchPeer(fromPeer)
		}
	}
}

// getOrCreateRoute allocates (or returns) the dedicated loopback UDP socket for
// one remote guest on the Host Bridge. Bound to 127.0.0.1:0 (kernel-assigned).
func (b *Bridge) getOrCreateRoute(peerID uint32) *hostRoute {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.ctx.Err() != nil {
		return nil
	}
	if rt, ok := b.routes[peerID]; ok {
		return rt
	}
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		return nil
	}
	_ = c.SetReadBuffer(2 << 20)
	rt := &hostRoute{peerID: peerID, conn: c}
	rt.lastActive.Store(time.Now().UnixNano())
	b.routes[peerID] = rt
	b.wg.Add(1)
	go b.hostRouteLoop(rt)
	return rt
}

func (b *Bridge) hostRouteLoop(rt *hostRoute) {
	defer b.wg.Done()
	buf := make([]byte, 65536)
	for {
		_ = rt.conn.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
		n, from, err := rt.conn.ReadFromUDP(buf)
		if err != nil {
			if b.ctx.Err() != nil {
				return
			}
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			return
		}
		rt.lastActive.Store(time.Now().UnixNano())
		channel := ChannelGame
		if from != nil {
			for i, t := range b.hostDiscTargets {
				if t.String() == from.String() || (t.Port == from.Port && i < ClientDiscPortCount) {
					channel = ChannelDisc(i)
					rt.lastDiscIdx.Store(int32(i))
					break
				}
			}
			if channel == ChannelGame && from.Port >= int(DefaultDiscPortBase) && from.Port <= int(DiscoveryPortLast) {
				// Host lobby answered from a port in the native discovery range not
				// explicitly listed: keep it on the guest's last discovery socket.
				channel = ChannelDisc(int(rt.lastDiscIdx.Load()))
			}
		}
		if n > MaxICV6Datagram {
			b.stOversizeRejected.Add(1)
			continue
		}
		if err := b.sendInnerToPeer(rt.peerID, InnerKindData, channel, buf[:n]); errors.Is(err, ErrPayloadTooLarge) {
			b.stOversizeRejected.Add(1)
		}
	}
}

func (b *Bridge) getOrCreatePeerLocked(id uint32) *remotePeer {
	if p := b.peers[id]; p != nil {
		return p
	}
	p := &remotePeer{id: id, punchNonce: randNonce64()}
	b.peers[id] = p
	return p
}

func (b *Bridge) addCandidateLocked(p *remotePeer, addr *net.UDPAddr) {
	if addr == nil || addr.Port <= 0 || addr.IP == nil || addr.IP.IsUnspecified() {
		return
	}
	s := addr.String()
	for _, c := range p.candidates {
		if c.String() == s {
			return
		}
	}
	if len(p.candidates) >= 8 {
		p.candidates = p.candidates[1:]
	}
	c := *addr
	p.candidates = append(p.candidates, &c)
}

func (b *Bridge) localCandidates() []*net.UDPAddr {
	b.mu.Lock()
	refl := b.reflexive
	b.mu.Unlock()
	var out []*net.UDPAddr
	if refl != nil {
		c := *refl
		out = append(out, &c)
	}
	wanLocal, ok := b.wan.LocalAddr().(*net.UDPAddr)
	if !ok || wanLocal.Port <= 0 {
		return out
	}
	if b.cfg.WANInterface != nil {
		// 固定网卡：只公布所选网卡上的地址，绝不公布其它网卡。
		if wanLocal.IP != nil && !wanLocal.IP.IsUnspecified() {
			c := *wanLocal
			out = append(out, &c)
		}
		return out
	}
	if wanLocal.IP != nil && !wanLocal.IP.IsUnspecified() {
		c := *wanLocal
		out = append(out, &c)
	}
	if ifAddrs, err := net.InterfaceAddrs(); err == nil {
		for _, a := range ifAddrs {
			ipNet, ok := a.(*net.IPNet)
			if !ok || ipNet.IP == nil || ipNet.IP.IsUnspecified() {
				continue
			}
			ip := ipNet.IP
			if ip.IsLoopback() && (wanLocal.IP == nil || !wanLocal.IP.IsLoopback()) {
				continue // only advertise 127.x when our WAN socket is itself on loopback
			}
			if ip.IsLinkLocalUnicast() {
				continue
			}
			out = append(out, &net.UDPAddr{IP: ip, Port: wanLocal.Port})
		}
	}
	return out
}

func (b *Bridge) sendRegister() {
	if b.relayAddr == nil {
		return
	}
	var tok [8]byte
	binary.BigEndian.PutUint64(tok[:], b.cfg.RelayToken)
	b.sendCVLRTo(CVLRKindRegister, 0, tok[:], b.relayAddr)
}

func (b *Bridge) sendCVLRTo(kind byte, dst uint32, payload []byte, to *net.UDPAddr) {
	seq := b.cvSeq.Add(1)
	bb, err := EncodeCVLR(kind, b.cfg.Room, b.cfg.PeerID, dst, seq, payload)
	if err != nil {
		return
	}
	_, _ = b.writeWAN(bb, to)
}

func (b *Bridge) sendSTUNQueries() {
	if !b.cfg.HolePunch || len(b.cfg.STUNServers) == 0 || b.wan == nil {
		return
	}
	now := time.Now()
	b.mu.Lock()
	for txn, t := range b.stunPending {
		if now.Sub(t) > 10*time.Second {
			delete(b.stunPending, txn)
		}
	}
	for _, srv := range b.cfg.STUNServers {
		addr, err := net.ResolveUDPAddr("udp", srv)
		if err != nil || addr.Port <= 0 {
			continue
		}
		var txn [12]byte
		req := newSTUNRequest(&txn)
		b.stunPending[txn] = now
		_, _ = b.writeWAN(req, addr)
	}
	b.mu.Unlock()
}

func (b *Bridge) punchPeer(peerID uint32) {
	if !b.cfg.HolePunch || peerID == b.cfg.PeerID {
		return
	}
	b.mu.Lock()
	p := b.peers[peerID]
	if p == nil {
		b.mu.Unlock()
		return
	}
	targets := make([]*net.UDPAddr, 0, len(p.candidates))
	if p.directAddr != nil {
		c := *p.directAddr
		targets = append(targets, &c)
	}
	if len(targets) == 0 || nowIsPunchRefresh(p, time.Now()) {
		for _, c := range p.candidates {
			cpy := *c
			targets = append(targets, &cpy)
			if len(targets) >= 6 {
				break
			}
		}
	}
	nonce := p.punchNonce
	b.mu.Unlock()

	for _, t := range targets {
		frame := buildPunch(punchProbe, b.cfg.Room, b.cfg.PeerID, peerID, nonce, b.authKey)
		if _, err := b.writeWAN(frame, t); err == nil {
			b.stPunchProbesSent.Add(1)
		}
	}
}

func nowIsPunchRefresh(p *remotePeer, now time.Time) bool {
	return now.Sub(p.lastDirectSeen) > 2*time.Second
}

func (b *Bridge) maintenanceLoop() {
	defer b.wg.Done()
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	lastHB := time.Now()
	lastSig := time.Time{}
	lastSTUN := time.Now()
	lastPunch := time.Now()
	lastReg := time.Now()
	for {
		select {
		case <-b.ctx.Done():
			return
		case <-b.signalKick:
			b.broadcastSignal()
			lastSig = time.Now()
		case now := <-tick.C:
			// 1) Relay registration & heartbeat keepalive (re-registers automatically
			//    if a relay restarts or drops registration).
			if now.Sub(lastReg) >= 3*time.Second {
				b.sendRegister()
				lastReg = now
			} else if now.Sub(lastHB) >= 2*time.Second {
				b.sendCVLRTo(CVLRKindHeartbeat, 0, nil, b.relayAddr)
				lastHB = now
			}

			// 2) STUN refresh every 10s.
			if now.Sub(lastSTUN) >= 10*time.Second {
				lastSTUN = now
				b.sendSTUNQueries()
			}

			// 3) Candidate signal broadcast + direct signal unicast (keeps candidate
			//    exchange alive over P2P even after the relay process stops).
			if now.Sub(lastSig) >= 2*time.Second {
				lastSig = now
				b.broadcastSignal()
				b.directSignalUnicast()
			}

			// 4) Hole-punch probes (burst until direct, keepalive afterwards).
			if b.cfg.HolePunch && now.Sub(lastPunch) >= 800*time.Millisecond {
				lastPunch = now
				b.mu.Lock()
				ids := make([]uint32, 0, len(b.peers))
				for id := range b.peers {
					ids = append(ids, id)
				}
				b.mu.Unlock()
				for _, id := range ids {
					b.punchPeer(id)
				}
			}

			// 5) Reap expired incomplete reassemblies and idle host routes.
			b.reassem.SweepExpired(now)
			if b.cfg.Role == RoleHost {
				idleLimit := b.cfg.PerGuestIdleTimeout
				b.mu.Lock()
				for id, rt := range b.routes {
					if now.Sub(time.Unix(0, rt.lastActive.Load())) > idleLimit {
						_ = rt.conn.Close()
						delete(b.routes, id)
					}
				}
				b.mu.Unlock()
			}
		}
	}
}

func (b *Bridge) broadcastSignal() {
	cands := b.localCandidates()
	if len(cands) == 0 {
		return
	}
	payload := encodeCandidates(cands)
	// dstPeer=0 broadcasts to all other registered room peers via CVLR relay.
	_ = b.sendInnerToPeer(0, InnerKindSignal, ChannelGame, payload)
}

func (b *Bridge) directSignalUnicast() {
	cands := b.localCandidates()
	if len(cands) == 0 {
		return
	}
	payload := encodeCandidates(cands)
	b.mu.Lock()
	type target struct {
		id   uint32
		addr *net.UDPAddr
	}
	var targets []target
	for id, p := range b.peers {
		if p.directAddr != nil {
			c := *p.directAddr
			targets = append(targets, target{id: id, addr: &c})
		}
	}
	b.mu.Unlock()
	for _, t := range targets {
		_ = b.sendInnerToPeer(t.id, InnerKindSignal, ChannelGame, payload)
	}
}
