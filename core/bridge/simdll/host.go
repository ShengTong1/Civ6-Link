package simdll

import (
	"crypto/rand"
	"encoding/binary"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

type hostPeer struct {
	nonce      uint64
	vip        uint32
	ep         *net.UDPAddr
	gameVport  uint16
	p2pCapable bool
	lastSeen   time.Time
}

type discMapping struct {
	vip  uint32
	ep   *net.UDPAddr
	last time.Time
}

// SimHost reproduces OverlayEngine host_game_receive / host_lobby_receive /
// host_game_send behavior (including the hp->ep overwrite rules at
// overlay_engine.cpp:459,487,525) over real loopback UDP sockets.
type SimHost struct {
	gameConn  *net.UDPConn
	lobbyConn []*net.UDPConn
	enableP2P bool
	autoDisc  bool
	roomTag   []byte

	mu          sync.Mutex
	hpeers      map[uint32]*hostPeer
	epoch       uint32
	tableSeq    uint32
	discByEP    map[string]uint32
	discByVIP   map[uint32]discMapping
	hpepChanges int

	GameInbox  chan Delivered
	LobbyInbox chan Delivered

	overflow  atomic.Uint64
	relayFwd  atomic.Uint64
	ctxDone   chan struct{}
	closeOnce sync.Once
	wg        sync.WaitGroup
}

// NewSimHost binds a loopback game socket and discCount loopback discovery sockets.
func NewSimHost(discCount int, enableP2P bool, autoDiscovery bool, roomTag string) (*SimHost, error) {
	return NewSimHostAt(&net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)}, discCount, enableP2P, autoDiscovery, roomTag)
}

// NewSimHostAt selects the game listener for explicit direct-path simulations.
// Discovery sockets always bind to loopback.
func NewSimHostAt(gameBind *net.UDPAddr, discCount int, enableP2P bool, autoDiscovery bool, roomTag string) (*SimHost, error) {
	if discCount < 1 {
		discCount = 1
	}
	gc, err := net.ListenUDP("udp4", gameBind)
	if err != nil {
		return nil, err
	}
	_ = gc.SetReadBuffer(4 << 20)
	var ep uint32
	_ = binary.Read(rand.Reader, binary.BigEndian, &ep)
	if ep == 0 {
		ep = 1
	}
	h := &SimHost{
		gameConn:   gc,
		enableP2P:  enableP2P,
		autoDisc:   autoDiscovery,
		roomTag:    append([]byte(nil), roomTag...),
		hpeers:     make(map[uint32]*hostPeer),
		epoch:      ep,
		tableSeq:   1,
		discByEP:   make(map[string]uint32),
		discByVIP:  make(map[uint32]discMapping),
		GameInbox:  make(chan Delivered, 32768),
		LobbyInbox: make(chan Delivered, 32768),
		ctxDone:    make(chan struct{}),
	}
	for i := 0; i < discCount; i++ {
		c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
		if err != nil {
			gc.Close()
			for _, lc := range h.lobbyConn {
				lc.Close()
			}
			return nil, err
		}
		h.lobbyConn = append(h.lobbyConn, c)
	}
	h.wg.Add(1 + len(h.lobbyConn))
	go h.gameLoop()
	for _, lc := range h.lobbyConn {
		go h.lobbyLoop(lc)
	}
	return h, nil
}

func (h *SimHost) Close() {
	h.closeOnce.Do(func() {
		close(h.ctxDone)
		_ = h.gameConn.Close()
		for _, c := range h.lobbyConn {
			_ = c.Close()
		}
		h.wg.Wait()
	})
}

func (h *SimHost) GameAddr() *net.UDPAddr { return h.gameConn.LocalAddr().(*net.UDPAddr) }
func (h *SimHost) GamePort() uint16       { return uint16(h.gameConn.LocalAddr().(*net.UDPAddr).Port) }
func (h *SimHost) DiscAddrs() []*net.UDPAddr {
	out := make([]*net.UDPAddr, len(h.lobbyConn))
	for i, c := range h.lobbyConn {
		out[i] = c.LocalAddr().(*net.UDPAddr)
	}
	return out
}

func (h *SimHost) hdrFlags() byte {
	f := HFHostOrigin
	if h.enableP2P {
		f |= HFP2PAllowed
	}
	return f
}

func (h *SimHost) gameLoop() {
	defer h.wg.Done()
	buf := make([]byte, 65536)
	for {
		_ = h.gameConn.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
		n, from, err := h.gameConn.ReadFromUDP(buf)
		if err != nil {
			select {
			case <-h.ctxDone:
				return
			default:
			}
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			return
		}
		h.onGameReceive(from, buf[:n])
	}
}

func (h *SimHost) lobbyLoop(lc *net.UDPConn) {
	defer h.wg.Done()
	buf := make([]byte, 65536)
	for {
		_ = lc.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
		n, from, err := lc.ReadFromUDP(buf)
		if err != nil {
			select {
			case <-h.ctxDone:
				return
			default:
			}
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			return
		}
		h.onLobbyReceive(lc, from, buf[:n])
	}
}

func (h *SimHost) push(ch chan Delivered, d Delivered) {
	select {
	case ch <- d:
	default:
		h.overflow.Add(1)
	}
}

func (h *SimHost) onGameReceive(from *net.UDPAddr, p []byte) {
	now := time.Now()
	if !isOverlay(p) {
		if from.IP.To4() != nil {
			h.push(h.GameInbox, Delivered{Data: append([]byte(nil), p...), SrcPort: uint16(from.Port)})
		}
		return
	}
	switch p[6] {
	case MsgJoinReq:
		if len(p) < 24 {
			return
		}
		nonce := get64(p[8:16])
		desired := get32(p[16:20])
		vport := get16(p[20:22])
		cap := (p[22] & 1) != 0
		if nonce == 0 {
			return
		}
		h.mu.Lock()
		var hp *hostPeer
		for _, cand := range h.hpeers {
			if cand.nonce == nonce {
				hp = cand
				break
			}
		}
		changed := false
		if hp == nil {
			v := h.allocVIPLocked(desired)
			if v == 0 {
				h.mu.Unlock()
				h.sendJoinAck(from, nonce, 0, JoinFull)
				return
			}
			hp = &hostPeer{nonce: nonce, vip: v, ep: copyAddr(from), gameVport: vport, p2pCapable: cap, lastSeen: now}
			h.hpeers[v] = hp
			changed = true
		}
		if !endpointEqual(hp.ep, from) {
			hp.ep = copyAddr(from)
			h.hpepChanges++
			changed = true
		}
		if hp.gameVport != vport || hp.p2pCapable != cap {
			hp.gameVport = vport
			hp.p2pCapable = cap
			changed = true
		}
		hp.lastSeen = now
		if changed {
			h.tableSeq++
		}
		assigned := hp.vip
		h.mu.Unlock()

		h.sendJoinAck(from, nonce, assigned, JoinOK)
		if changed {
			h.broadcastTable()
		}

	case MsgHeartbeat:
		if len(p) < 24 {
			return
		}
		v := get32(p[8:12])
		ep := get32(p[12:16])
		ts := get64(p[16:24])
		h.mu.Lock()
		hp := h.hpeers[v]
		if hp == nil || ep != h.epoch {
			h.mu.Unlock()
			h.sendJoinAck(from, 0, 0, JoinRejoin)
			return
		}
		hp.lastSeen = now
		moved := !endpointEqual(hp.ep, from)
		if moved {
			hp.ep = copyAddr(from)
			h.hpepChanges++
			h.tableSeq++
		}
		seq := h.tableSeq
		pc := len(h.hpeers)
		h.mu.Unlock()

		b := make([]byte, 44)
		writeHdr(b, MsgHeartbeatAck, h.hdrFlags())
		put32(b[8:12], h.epoch)
		put64(b[12:20], ts)
		b[20] = 1
		b[21] = byte(pc)
		put16(b[22:24], uint16(from.Port))
		copy(b[24:40], from.IP.To4())
		put32(b[40:44], seq)
		_, _ = h.gameConn.WriteToUDP(b, from)
		if moved {
			h.broadcastTable()
		}

	case MsgLeave:
		if len(p) < 20 {
			return
		}
		v, nonce := get32(p[8:12]), get64(p[12:20])
		h.mu.Lock()
		hp := h.hpeers[v]
		removed := false
		if hp != nil && hp.nonce == nonce {
			delete(h.hpeers, v)
			h.tableSeq++
			removed = true
		}
		h.mu.Unlock()
		if removed {
			h.broadcastTable()
		}

	case MsgDirectData:
		// Mirrors overlay_engine.cpp:516-536 (hp->ep overwrite trap).
		if len(p) < 16 {
			return
		}
		src := get32(p[8:12])
		sport := get16(p[12:14])
		h.mu.Lock()
		hp := h.hpeers[src]
		if hp == nil {
			h.mu.Unlock()
			return
		}
		if !endpointEqual(hp.ep, from) {
			// family==1 both -> overwrite hp->ep and broadcast PeerTable
			hp.ep = copyAddr(from)
			h.hpepChanges++
			h.tableSeq++
			h.mu.Unlock()
			h.broadcastTable()
		} else {
			h.mu.Unlock()
		}
		h.mu.Lock()
		if hp2 := h.hpeers[src]; hp2 != nil {
			hp2.lastSeen = now
		}
		h.mu.Unlock()
		h.push(h.GameInbox, Delivered{FromVIP: src, SrcPort: sport, Data: append([]byte(nil), p[16:]...)})

	case MsgRelayData:
		// Mirrors overlay_engine.cpp:537-565: forwards raw ICV6 frame to d->ep.
		if len(p) < 20 {
			return
		}
		src := get32(p[8:12])
		dst := get32(p[12:16])
		sport := get16(p[16:18])
		h.mu.Lock()
		hp := h.hpeers[src]
		if hp == nil {
			h.mu.Unlock()
			return
		}
		hp.lastSeen = now
		if dst == HostVIP {
			h.mu.Unlock()
			h.push(h.GameInbox, Delivered{FromVIP: src, SrcPort: sport, Data: append([]byte(nil), p[20:]...)})
			return
		}
		d := h.hpeers[dst]
		if d == nil {
			h.mu.Unlock()
			return
		}
		to := copyAddr(d.ep)
		h.mu.Unlock()
		if _, err := h.gameConn.WriteToUDP(p, to); err == nil {
			h.relayFwd.Add(1)
		}

	case MsgP2PPing:
		if len(p) < 32 {
			return
		}
		b := make([]byte, 32)
		writeHdr(b, MsgP2PPong, h.hdrFlags())
		put32(b[8:12], HostVIP)
		copy(b[12:16], p[8:12])
		copy(b[16:32], p[16:32])
		_, _ = h.gameConn.WriteToUDP(b, from)
		h.mu.Lock()
		if hp := h.hpeers[get32(p[8:12])]; hp != nil {
			hp.lastSeen = now
		}
		h.mu.Unlock()
	}
}

func (h *SimHost) allocVIPLocked(desired uint32) uint32 {
	if len(h.hpeers) >= 39 {
		return 0
	}
	usable := func(v uint32) bool {
		b3 := v & 0xFF
		return vipInNet(v) && b3 >= 2 && b3 <= 254 && h.hpeers[v] == nil
	}
	if desired != 0 && usable(desired) {
		return desired
	}
	for b3 := 2; b3 <= 254; b3++ {
		v := 0xA9FEFE00 | uint32(b3)
		if usable(v) {
			return v
		}
	}
	return 0
}

func (h *SimHost) sendJoinAck(to *net.UDPAddr, nonce uint64, vip uint32, status byte) {
	h.mu.Lock()
	entries := h.buildEntriesLocked()
	epoch := h.epoch
	h.mu.Unlock()
	b := make([]byte, 32+len(entries)*24)
	writeHdr(b, MsgJoinAck, h.hdrFlags())
	put64(b[8:16], nonce)
	put32(b[16:20], vip)
	put32(b[20:24], HostVIP)
	put32(b[24:28], epoch)
	b[28] = status
	if h.enableP2P {
		b[29] = 1
	}
	b[30] = byte(len(entries))
	for i, e := range entries {
		encodePeerEntry(b[32+i*24:], e)
	}
	_, _ = h.gameConn.WriteToUDP(b, to)
}

func (h *SimHost) buildEntriesLocked() []peerEntry {
	out := make([]peerEntry, 0, len(h.hpeers)+1)
	hostFlags := PFIsHost
	if h.enableP2P {
		hostFlags |= PFP2PCapable
	}
	out = append(out, peerEntry{vip: HostVIP, flags: hostFlags})
	for _, hp := range h.hpeers {
		f := byte(0)
		if hp.p2pCapable {
			f = PFP2PCapable
		}
		out = append(out, peerEntry{
			vip: hp.vip, addrFamily: 1, flags: f,
			observedPort: uint16(hp.ep.Port), observedAddr: addrBytes4(hp.ep.IP),
		})
	}
	return out
}

func (h *SimHost) broadcastTable() {
	h.mu.Lock()
	entries := h.buildEntriesLocked()
	seq := h.tableSeq
	var targets []*net.UDPAddr
	for _, hp := range h.hpeers {
		targets = append(targets, copyAddr(hp.ep))
	}
	h.mu.Unlock()
	b := make([]byte, 20+len(entries)*24)
	writeHdr(b, MsgPeerTable, h.hdrFlags())
	put32(b[8:12], h.epoch)
	put32(b[12:16], seq)
	b[16] = byte(len(entries))
	for i, e := range entries {
		encodePeerEntry(b[20+i*24:], e)
	}
	for _, to := range targets {
		_, _ = h.gameConn.WriteToUDP(b, to)
	}
}

func (h *SimHost) onLobbyReceive(lc *net.UDPConn, from *net.UDPAddr, p []byte) {
	if isOverlay(p) {
		if p[6] != MsgDiscoverReq || len(p) < 20 {
			return
		}
		// disc_map_ep maps by full endpoint (IP+port).
		h.mu.Lock()
		key := from.String()
		dv, ok := h.discByEP[key]
		if !ok {
			dv = h.allocDiscVIPLocked()
			h.discByEP[key] = dv
		}
		epc := *from
		h.discByVIP[dv] = discMapping{vip: dv, ep: &epc, last: time.Now()}
		h.mu.Unlock()
		h.push(h.LobbyInbox, Delivered{FromVIP: dv, SrcPort: uint16(from.Port), Data: append([]byte(nil), p[16:len(p)]...)})
		if h.autoDisc && len(p) >= 20 && string(p[16:20]) == string(LobbyReq[:]) {
			respRaw := append(append([]byte(nil), LobbyResp[:]...), h.roomTag...)
			b := make([]byte, 16+len(respRaw))
			writeHdr(b, MsgDiscoverResp, h.hdrFlags())
			put32(b[8:12], HostVIP)
			put16(b[12:14], h.GamePort())
			copy(b[16:], respRaw)
			// Reply from the receiving discovery socket to the Host Bridge's
			// per-guest endpoint; advertise the native game port.
			_, _ = lc.WriteToUDP(b, from)
		}
		return
	}
	if len(p) >= 4 && string(p[:4]) == string(LobbyReq[:]) {
		h.push(h.LobbyInbox, Delivered{SrcPort: uint16(from.Port), Data: append([]byte(nil), p...)})
	}
}

func (h *SimHost) allocDiscVIPLocked() uint32 {
	for b3 := 1; b3 <= 254; b3++ {
		v := 0xA9FEFD00 | uint32(b3)
		if _, ok := h.discByVIP[v]; !ok {
			return v
		}
	}
	return 0xA9FEFD01
}

// Snapshot returns VIP -> hp->ep.String() and the cumulative hp->ep overwrite count.
func (h *SimHost) Snapshot() (eps map[uint32]string, hpepChanges int, epoch uint32) {
	h.mu.Lock()
	defer h.mu.Unlock()
	eps = make(map[uint32]string, len(h.hpeers))
	for v, hp := range h.hpeers {
		eps[v] = hp.ep.String()
	}
	return eps, h.hpepChanges, h.epoch
}

// HostSendTo sends a game payload from the host DLL to targetVIP using MSG_DIRECT_DATA.
func (h *SimHost) HostSendTo(targetVIP uint32, targetVPort uint16, payload []byte) error {
	h.mu.Lock()
	hp := h.hpeers[targetVIP]
	if hp == nil {
		h.mu.Unlock()
		return &net.AddrError{Err: "no such host peer VIP", Addr: "vip"}
	}
	to := copyAddr(hp.ep)
	h.mu.Unlock()
	b := make([]byte, 16+len(payload))
	writeHdr(b, MsgDirectData, h.hdrFlags())
	put32(b[8:12], HostVIP)
	put16(b[12:14], h.GamePort())
	put16(b[14:16], targetVPort)
	copy(b[16:], payload)
	_, err := h.gameConn.WriteToUDP(b, to)
	return err
}

func (h *SimHost) Overflow() uint64       { return h.overflow.Load() }
func (h *SimHost) RelayForwarded() uint64 { return h.relayFwd.Load() }

func copyAddr(a *net.UDPAddr) *net.UDPAddr {
	if a == nil {
		return nil
	}
	c := *a
	c.IP = append(net.IP(nil), a.IP...)
	return &c
}
