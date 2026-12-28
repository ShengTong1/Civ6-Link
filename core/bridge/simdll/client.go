package simdll

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

type clientPeerObs struct {
	obsPort uint16
	obsIP   net.IP
	flags   byte
}

const discoveryPortCount = 4 // configured-host discovery channels in overlay_engine.cpp

type DiscoveryReply struct {
	Delivered
	GamePort uint16 // effective port used when selecting the discovered host
}

// SimClient mirrors client_game_receive / client_game_send / client_lobby_*
// from overlay_engine.cpp over real loopback sockets.
type SimClient struct {
	gameConn            *net.UDPConn
	lobbyConn           *net.UDPConn
	hostEp              *net.UDPAddr
	discoveryBase       uint16
	bridgeDiscoveryBase uint16
	enableP2P           bool
	nonce               uint64

	mu         sync.Mutex
	joined     bool
	localVip   uint32
	lastVip    uint32
	cEpoch     uint32
	cP2PPolicy uint8
	cpeers     map[uint32]clientPeerObs

	AppInbox  chan Delivered
	DiscInbox chan DiscoveryReply

	overflow  atomic.Uint64
	ctxDone   chan struct{}
	closeOnce sync.Once
	wg        sync.WaitGroup
}

func NewSimClient(hostDataAddr string, discoveryBase, bridgeDiscoveryBase uint16, enableP2P bool) (*SimClient, error) {
	return NewSimClientAt(hostDataAddr, discoveryBase, bridgeDiscoveryBase, enableP2P, net.IPv4(127, 0, 0, 1))
}

// NewSimClientAt selects the game socket's local IPv4 address for direct-path
// simulations. Discovery remains local.
func NewSimClientAt(hostDataAddr string, discoveryBase, bridgeDiscoveryBase uint16, enableP2P bool, gameBindIP net.IP) (*SimClient, error) {
	hep, err := net.ResolveUDPAddr("udp4", hostDataAddr)
	if err != nil {
		return nil, err
	}
	gc, err := net.ListenUDP("udp4", &net.UDPAddr{IP: gameBindIP})
	if err != nil {
		return nil, err
	}
	_ = gc.SetReadBuffer(4 << 20)
	lc, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		gc.Close()
		return nil, err
	}
	var nb [8]byte
	_, _ = rand.Read(nb[:])
	nonce := binary.BigEndian.Uint64(nb[:])
	if nonce == 0 {
		nonce = 1
	}
	c := &SimClient{
		gameConn: gc, lobbyConn: lc, hostEp: hep, enableP2P: enableP2P, nonce: nonce,
		discoveryBase: discoveryBase, bridgeDiscoveryBase: bridgeDiscoveryBase,
		cpeers:    make(map[uint32]clientPeerObs),
		AppInbox:  make(chan Delivered, 32768),
		DiscInbox: make(chan DiscoveryReply, 32768),
		ctxDone:   make(chan struct{}),
	}
	c.wg.Add(3)
	go c.gameLoop()
	go c.lobbyLoop()
	go c.tickLoop()
	return c, nil
}

func (c *SimClient) Close() {
	c.closeOnce.Do(func() {
		close(c.ctxDone)
		_ = c.gameConn.Close()
		_ = c.lobbyConn.Close()
		c.wg.Wait()
	})
}

func (c *SimClient) VIP() uint32 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.joined {
		return 0
	}
	return c.localVip
}

func (c *SimClient) P2PPolicy() uint8 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cP2PPolicy
}

func (c *SimClient) EnabledP2P() bool { return c.enableP2P }

func (c *SimClient) gamePort() uint16 {
	return uint16(c.gameConn.LocalAddr().(*net.UDPAddr).Port)
}

func (c *SimClient) hdrFlags() byte {
	c.mu.Lock()
	p2p := c.enableP2P && c.cP2PPolicy != 0
	c.mu.Unlock()
	if p2p {
		return HFP2PAllowed
	}
	return 0
}

func (c *SimClient) gameLoop() {
	defer c.wg.Done()
	buf := make([]byte, 65536)
	for {
		_ = c.gameConn.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
		n, from, err := c.gameConn.ReadFromUDP(buf)
		if err != nil {
			select {
			case <-c.ctxDone:
				return
			default:
			}
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			return
		}
		c.onGameReceive(from, buf[:n])
	}
}

func (c *SimClient) lobbyLoop() {
	defer c.wg.Done()
	buf := make([]byte, 65536)
	for {
		_ = c.lobbyConn.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
		n, from, err := c.lobbyConn.ReadFromUDP(buf)
		if err != nil {
			select {
			case <-c.ctxDone:
				return
			default:
			}
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			return
		}
		b := buf[:n]
		if isOverlay(b) && b[6] == MsgDiscoverResp && len(b) >= 20 {
			gamePort := get16(b[12:14])
			lobbyPort := uint16(from.Port)
			idx := from.Port - int(c.bridgeDiscoveryBase)
			if c.bridgeDiscoveryBase != 0 && idx >= 0 && idx < discoveryPortCount {
				gamePort = uint16(c.hostEp.Port)
				lobbyPort = c.discoveryBase + uint16(idx)
			} else if gamePort == 0 {
				gamePort = uint16(c.hostEp.Port)
			}
			c.DiscInbox <- DiscoveryReply{
				Delivered: Delivered{FromVIP: get32(b[8:12]), SrcPort: lobbyPort, Data: append([]byte(nil), b[16:]...)},
				GamePort:  gamePort,
			}
		}
	}
}

func (c *SimClient) tickLoop() {
	defer c.wg.Done()
	t := time.NewTicker(100 * time.Millisecond)
	defer t.Stop()
	lastJoin := time.Time{}
	lastHB := time.Time{}
	for {
		select {
		case <-c.ctxDone:
			return
		case now := <-t.C:
			c.mu.Lock()
			joined := c.joined
			vip := c.localVip
			ep := c.cEpoch
			epochOK := c.cEpoch != 0
			c.mu.Unlock()
			if !joined && now.Sub(lastJoin) >= 250*time.Millisecond {
				lastJoin = now
				_ = c.sendJoin()
			} else if joined && epochOK && now.Sub(lastHB) >= 500*time.Millisecond {
				lastHB = now
				b := make([]byte, 24)
				writeHdr(b, MsgHeartbeat, c.hdrFlags())
				put32(b[8:12], vip)
				put32(b[12:16], ep)
				put64(b[16:24], uint64(now.UnixMilli()))
				_, _ = c.gameConn.WriteToUDP(b, c.hostEp)
			}
		}
	}
}

func (c *SimClient) sendJoin() error {
	b := make([]byte, 24)
	writeHdr(b, MsgJoinReq, 0) // enable_p2p=false -> HF_P2P_ALLOWED=0
	put64(b[8:16], c.nonce)
	put32(b[16:20], c.lastVip)
	put16(b[20:22], c.gamePort())
	if c.enableP2P {
		b[22] = 1
	}
	_, err := c.gameConn.WriteToUDP(b, c.hostEp)
	return err
}

func (c *SimClient) Join(timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if c.VIP() != 0 {
			return nil
		}
		_ = c.sendJoin()
		time.Sleep(20 * time.Millisecond)
	}
	return errors.New("sim client join timed out")
}

func (c *SimClient) onGameReceive(from *net.UDPAddr, p []byte) {
	if !isOverlay(p) {
		return
	}
	fromHost := sameAddr(from, c.hostEp) // exact C++ same_addr: IP only, not port!
	switch p[6] {
	case MsgJoinAck:
		if len(p) < 32 || !fromHost {
			return
		}
		status := p[28]
		if status == JoinRejoin {
			c.mu.Lock()
			c.joined = false
			c.cpeers = make(map[uint32]clientPeerObs)
			c.mu.Unlock()
			_ = c.sendJoin()
			return
		}
		if get64(p[8:16]) != c.nonce || status != JoinOK {
			return
		}
		assigned := get32(p[16:20])
		epoch := get32(p[24:28])
		if !vipInNet(assigned) {
			return
		}
		count := int(p[30])
		if len(p) < 32+count*24 {
			return
		}
		c.mu.Lock()
		if c.cEpoch != epoch {
			c.cpeers = make(map[uint32]clientPeerObs)
		}
		c.joined = true
		c.localVip = assigned
		c.lastVip = assigned
		c.cEpoch = epoch
		c.cP2PPolicy = p[29]
		c.applyEntriesLocked(p[32:], count)
		c.mu.Unlock()

	case MsgPeerTable:
		if len(p) < 20 || !fromHost {
			return
		}
		c.mu.Lock()
		if !c.joined || get32(p[8:12]) != c.cEpoch {
			c.mu.Unlock()
			return
		}
		count := int(p[16])
		if len(p) >= 20+count*24 {
			c.applyEntriesLocked(p[20:], count)
		}
		c.mu.Unlock()

	case MsgHeartbeatAck:
		if len(p) < 44 || !fromHost {
			return
		}
		// heartbeat ack updates last_host_rx_ (keeps session alive); epoch checked implicitly
	case MsgLeave:
		if len(p) < 20 || !fromHost {
			return
		}
		if get32(p[8:12]) == HostVIP {
			c.mu.Lock()
			c.joined = false
			c.cpeers = make(map[uint32]clientPeerObs)
			c.mu.Unlock()
		}

	case MsgDirectData:
		if len(p) < 16 {
			return
		}
		src := get32(p[8:12])
		sport := get16(p[12:14])
		if src == HostVIP {
			if !fromHost {
				return
			}
			c.AppInbox <- Delivered{FromVIP: src, SrcPort: sport, Data: append([]byte(nil), p[16:]...)}
			return
		}
		c.mu.Lock()
		_, known := c.peersHas(src)
		c.mu.Unlock()
		if known {
			c.AppInbox <- Delivered{FromVIP: src, SrcPort: sport, Data: append([]byte(nil), p[16:]...)}
		}

	case MsgRelayData:
		if len(p) < 20 || !fromHost {
			return
		}
		src := get32(p[8:12])
		dst := get32(p[12:16])
		sport := get16(p[16:18])
		c.mu.Lock()
		joined, myVip := c.joined, c.localVip
		c.mu.Unlock()
		if !joined || dst != myVip || !vipInNet(src) {
			return
		}
		c.AppInbox <- Delivered{FromVIP: src, SrcPort: sport, Data: append([]byte(nil), p[20:]...)}

	case MsgP2PPing:
		if len(p) < 32 {
			return
		}
		src := get32(p[8:12])
		if src == HostVIP && fromHost {
			b := make([]byte, 32)
			writeHdr(b, MsgP2PPong, c.hdrFlags())
			c.mu.Lock()
			lv := c.localVip
			c.mu.Unlock()
			put32(b[8:12], lv)
			put32(b[12:16], HostVIP)
			copy(b[16:32], p[16:32])
			_, _ = c.gameConn.WriteToUDP(b, from)
			return
		}
	}
}

func (c *SimClient) peersHas(v uint32) (clientPeerObs, bool) {
	p, ok := c.cpeers[v]
	return p, ok
}

func (c *SimClient) applyEntriesLocked(entries []byte, count int) {
	if c.cpeers == nil {
		c.cpeers = make(map[uint32]clientPeerObs)
	}
	seen := make(map[uint32]bool)
	for i := 0; i < count; i++ {
		e := decodePeerEntry(entries[i*24:])
		if !vipInNet(e.vip) || e.vip == c.localVip || (e.flags&PFIsHost) != 0 || e.vip == HostVIP {
			continue
		}
		seen[e.vip] = true
		c.cpeers[e.vip] = clientPeerObs{
			obsPort: e.observedPort,
			obsIP:   append(net.IP(nil), e.observedAddr[:4]...),
			flags:   e.flags,
		}
	}
	for v := range c.cpeers {
		if !seen[v] {
			delete(c.cpeers, v)
		}
	}
}

// SendTo mirrors client_game_send for non-broadcast overlay VIPs. With
// enable_p2p=false guest-to-guest always uses MSG_RELAY_DATA via host_ep_.
func (c *SimClient) SendTo(dstVIP uint32, payload []byte) error {
	c.mu.Lock()
	joined, myVip := c.joined, c.localVip
	_, known := c.cpeers[dstVIP]
	c.mu.Unlock()
	if !joined {
		return errors.New("sim client not joined")
	}
	if dstVIP == HostVIP {
		b := make([]byte, 16+len(payload))
		writeHdr(b, MsgDirectData, c.hdrFlags())
		put32(b[8:12], myVip)
		put16(b[12:14], c.gamePort())
		put16(b[14:16], 62056)
		copy(b[16:], payload)
		_, err := c.gameConn.WriteToUDP(b, c.hostEp)
		return err
	}
	if !known {
		return errors.New("destination VIP not in simulated peer table")
	}
	// use_direct = false when enable_p2p=false -> send MSG_RELAY_DATA to host_ep_.
	b := make([]byte, 20+len(payload))
	writeHdr(b, MsgRelayData, c.hdrFlags())
	put32(b[8:12], myVip)
	put32(b[12:16], dstVIP)
	put16(b[16:18], c.gamePort())
	put16(b[18:20], 62056)
	copy(b[20:], payload)
	_, err := c.gameConn.WriteToUDP(b, c.hostEp)
	return err
}

// SendRawGame writes a raw datagram from the client game socket straight to the
// guest Bridge data port (used for oversize MTU rejection tests).
func (c *SimClient) SendRawGame(b []byte) error {
	_, err := c.gameConn.WriteToUDP(b, c.hostEp)
	return err
}

// Discover models the overlay request produced by a game broadcast to gamePort.
func (c *SimClient) Discover(gamePort uint16) error {
	idx := int(gamePort) - int(c.discoveryBase)
	if idx < 0 || idx >= discoveryPortCount {
		return errors.New("game discovery port outside configured-host channels")
	}
	target := *c.hostEp
	target.Port = int(gamePort)
	if c.bridgeDiscoveryBase != 0 {
		target.Port = int(c.bridgeDiscoveryBase) + idx
	}
	b := make([]byte, 20)
	writeHdr(b, MsgDiscoverReq, c.hdrFlags())
	put64(b[8:16], c.nonce)
	copy(b[16:20], LobbyReq[:])
	_, err := c.lobbyConn.WriteToUDP(b, &target)
	return err
}

// PeerObserved returns vip -> "ip:observedPort" from simulated peer table.
func (c *SimClient) PeerObserved() map[uint32]string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[uint32]string, len(c.cpeers))
	for v, p := range c.cpeers {
		out[v] = (&net.UDPAddr{IP: p.obsIP, Port: int(p.obsPort)}).String()
	}
	return out
}

func (c *SimClient) Overflow() uint64 { return c.overflow.Load() }
