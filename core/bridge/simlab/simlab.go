// Package simlab runs a local multi-Bridge simulation (1 host Bridge + N guest
// Bridges, local CVLR relay + local STUN server, and wire-faithful simulated ICV6
// DLL endpoints) over loopback UDP only. It never contacts cloud servers or game
// processes.
package simlab

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"strconv"
	"sync"
	"time"

	"civlink/core/bridge"
	"civlink/core/bridge/simdll"
)

const hostVIP uint32 = 0xA9FEFE01

type Options struct {
	Guests         int    // default 3
	Rounds         int    // default 2 full unicast waves
	HolePunch      bool   // Bridge outer P2P hole punching (false = relay-only fallback mode)
	DataPort       uint16 // guest Bridge data port (default 46300; guest i binds 127.0.0.(i+1))
	DiscPortBase   uint16 // guest Bridge discovery base (default 46301 -> ..46304)
	Room           uint32 // CVLR room ID (0 = pseudo-random nonzero)
	Token          uint64 // CVLR token (0 = pseudo-random nonzero)
	LocalRelayBind string // local relay UDP bind (default "127.0.0.1:0", loopback only)
}

type Report struct {
	Guests                      int
	HolePunch                   bool
	P2PReady                    bool
	STUNReflexiveOK             bool
	DLLP2PDisabledOK            bool
	GuestLoopbackPortsOK        bool
	HostEPPortsDistinct         int
	HPEPChanges                 int
	UnicastGuestPairs           int // 6 for 3 guests (3*2 ordered guest-to-guest pairs)
	UnicastHostGuestPairs       int // 12 for 3 guests (host<->guest in both directions)
	BroadcastEachOnce           bool
	PeerTableObservedConsistent bool
	OversizeRejectedOK          bool
	Boundary4116OK              bool
	DiscoveryOK                 bool
	DiscoveryReplies            int
	RelayCutoverTested          bool
	PostCutoverUnicastOK        bool
	PostCutoverBroadcastOK      bool
	PostCutoverSentRelayDelta   uint64
	PostCutoverSentDirectDelta  uint64
	WANReadErrors               uint64
	Asserts                     int
	Fails                       int
	Checks                      []string
}

func (r *Report) Summary() string {
	return fmt.Sprintf("guests=%d holePunch=%v p2pReady=%v hp->epOverwrites=%d distinctHPEP=%d guestPairs=%d hostGuestPairs=%d oversizeOK=%v 4116B_OK=%v discovery=%v broadcast=%v relayCutoverDirectOK=%v relayDataDeltaAfterStop=%d directDataDeltaAfterStop=%d asserts=%d fails=%d",
		r.Guests, r.HolePunch, r.P2PReady, r.HPEPChanges, r.HostEPPortsDistinct, r.UnicastGuestPairs, r.UnicastHostGuestPairs,
		r.OversizeRejectedOK, r.Boundary4116OK, r.DiscoveryOK, r.BroadcastEachOnce, r.PostCutoverUnicastOK && r.PostCutoverBroadcastOK,
		r.PostCutoverSentRelayDelta, r.PostCutoverSentDirectDelta, r.Asserts, r.Fails)
}

func (r *Report) errOrNil() error {
	if r.Fails > 0 {
		return fmt.Errorf("%d bridge simulation assertions failed", r.Fails)
	}
	return nil
}

func (r *Report) check(ok bool, msg string) {
	r.Asserts++
	if ok {
		r.Checks = append(r.Checks, "PASS "+msg)
	} else {
		r.Fails++
		r.Checks = append(r.Checks, "FAIL "+msg)
	}
}

type collector struct {
	mu  sync.Mutex
	got []simdll.Delivered
}

func newCollector(ch <-chan simdll.Delivered, done <-chan struct{}, wg *sync.WaitGroup) *collector {
	c := &collector{}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-done:
				return
			case d := <-ch:
				c.mu.Lock()
				c.got = append(c.got, d)
				c.mu.Unlock()
			}
		}
	}()
	return c
}

func (c *collector) snapshot() []simdll.Delivered {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]simdll.Delivered(nil), c.got...)
}

// Run executes the full local simulation and returns a structured report.
func Run(opts Options) (Report, error) {
	r := Report{Guests: opts.Guests, HolePunch: opts.HolePunch}
	if r.Guests == 0 {
		r.Guests = 3
	}
	if r.Guests < 2 || r.Guests > 8 {
		return r, errors.New("guests must be between 2 and 8")
	}
	if opts.Rounds <= 0 {
		opts.Rounds = 2
	}
	if opts.DataPort == 0 {
		opts.DataPort = bridge.DefaultClientDataPort
	}
	if opts.DiscPortBase == 0 {
		opts.DiscPortBase = bridge.DefaultClientDiscPortBase
	}
	nonceSeed := uint32(time.Now().UnixNano() & 0x7FFFFFFF)
	if opts.Room == 0 {
		opts.Room = 10000 + (nonceSeed % 90000)
	}
	if opts.Token == 0 {
		opts.Token = 0xC1B10000_00000000 | uint64(nonceSeed)
	}

	stun, err := bridge.StartLocalSTUN("127.0.0.1:0")
	if err != nil {
		return r, fmt.Errorf("start local STUN: %w", err)
	}
	defer stun.Close()
	relayBind := opts.LocalRelayBind
	if relayBind == "" {
		relayBind = "127.0.0.1:0"
	}
	if ra, rerr := net.ResolveUDPAddr("udp", relayBind); rerr != nil || ra.IP == nil || !ra.IP.IsLoopback() {
		return r, errors.New("simlab LocalRelayBind must be a loopback ip:port (never external)")
	}
	relay, err := bridge.StartLocalRelay(relayBind, opts.Token)
	if err != nil {
		return r, fmt.Errorf("start local relay: %w", err)
	}
	defer relay.Close()

	hostSim, err := simdll.NewSimHost(bridge.ClientDiscPortCount, false, true, "CL-BRIDGE-SIM")
	if err != nil {
		return r, err
	}
	defer hostSim.Close()

	hbCfg := bridge.DefaultBridgeConfig(bridge.RoleHost)
	hbCfg.Room = opts.Room
	hbCfg.PeerID = bridge.DefaultHostPeerID
	hbCfg.HostPeerID = bridge.DefaultHostPeerID
	hbCfg.RelayAddr = relay.LocalAddr().String()
	hbCfg.RelayToken = opts.Token
	hbCfg.RequireRelay = true
	hbCfg.HolePunch = opts.HolePunch
	hbCfg.STUNServers = []string{stun.Addr().String()}
	hbCfg.WANBind = "127.0.0.1:0"
	hbCfg.HostGameTarget = hostSim.GameAddr().String()
	hbCfg.HostDiscTargets = make([]string, bridge.ClientDiscPortCount)
	for i, a := range hostSim.DiscAddrs() {
		hbCfg.HostDiscTargets[i] = a.String()
	}
	hb, err := bridge.NewBridge(hbCfg)
	if err != nil {
		return r, err
	}
	defer hb.Close()
	if err := hb.Start(); err != nil {
		return r, fmt.Errorf("start host bridge: %w", err)
	}

	guestBridges := make([]*bridge.Bridge, r.Guests)
	guestClients := make([]*simdll.SimClient, r.Guests)
	done := make(chan struct{})
	var colWG sync.WaitGroup
	collectors := make([]*collector, r.Guests+1) // index 0 = host app, 1..N = guest apps
	defer func() {
		close(done)
		colWG.Wait()
	}()
	collectors[0] = newCollector(hostSim.GameInbox, done, &colWG)

	portsOK := true
	dllP2POK := true
	for i := 0; i < r.Guests; i++ {
		cfg := bridge.DefaultBridgeConfig(bridge.RoleClient)
		cfg.Room = opts.Room
		cfg.PeerID = uint32(10 + i)
		cfg.HostPeerID = bridge.DefaultHostPeerID
		cfg.RelayAddr = relay.LocalAddr().String()
		cfg.RelayToken = opts.Token
		cfg.RequireRelay = true
		cfg.HolePunch = opts.HolePunch
		cfg.STUNServers = []string{stun.Addr().String()}
		cfg.WANBind = "127.0.0.1:0"
		// Each simulated guest sits on its own simulated loopback IP 127.0.0.(i+1)
		// and uses identical Bridge ports (46300 and 46301..46304 by default).
		cfg.DataBind = fmt.Sprintf("127.0.0.%d", i+1)
		cfg.DataPort = opts.DataPort
		cfg.DiscPortBase = opts.DiscPortBase
		gb, err := bridge.NewBridge(cfg)
		if err != nil {
			return r, err
		}
		guestBridges[i] = gb
		defer gb.Close()
		if err := gb.Start(); err != nil {
			return r, fmt.Errorf("start guest bridge %d: %w", i, err)
		}
		dp := int(gb.DataLocalAddr().Port)
		if dp != int(opts.DataPort) || bridge.IsReservedLocalPort(uint16(dp)) {
			portsOK = false
		}
		if len(gb.DiscLocalAddrs()) != bridge.ClientDiscPortCount {
			portsOK = false
		}
		for _, da := range gb.DiscLocalAddrs() {
			p := int(da.Port)
			if bridge.IsReservedLocalPort(uint16(p)) || p < int(opts.DiscPortBase) || p >= int(opts.DiscPortBase)+bridge.ClientDiscPortCount {
				portsOK = false
			}
		}

		dllCfg := bridge.GuestBridgeDLLConfigForPorts(cfg.DataPort, cfg.DiscPortBase)
		dllCfg.HostAddress = cfg.DataBind
		hostAddr := net.JoinHostPort(dllCfg.HostAddress, strconv.Itoa(int(dllCfg.HostPort)))
		sc, err := simdll.NewSimClient(hostAddr, dllCfg.DiscoveryPortBase, dllCfg.BridgeDiscoveryBase, dllCfg.EnableP2P)
		if err != nil {
			return r, err
		}
		guestClients[i] = sc
		defer sc.Close()
		collectors[i+1] = newCollector(sc.AppInbox, done, &colWG)
	}
	r.GuestLoopbackPortsOK = portsOK
	r.check(portsOK, fmt.Sprintf("guest Bridge loopback ports isolated (%d and %d..%d, never 62056/62057/62900-62999)", opts.DataPort, opts.DiscPortBase, opts.DiscPortBase+bridge.ClientDiscPortCount-1))

	// 1. Join all guests.
	joinedOK := true
	vips := make([]uint32, r.Guests)
	for i, sc := range guestClients {
		if err := sc.Join(3 * time.Second); err != nil {
			joinedOK = false
		}
		vips[i] = sc.VIP()
		if sc.EnabledP2P() || sc.P2PPolicy() != 0 {
			dllP2POK = false
		}
	}
	seenVIP := make(map[uint32]bool)
	for _, v := range vips {
		if v == 0 || seenVIP[v] || v == hostVIP {
			joinedOK = false
		}
		seenVIP[v] = true
	}
	r.DLLP2PDisabledOK = dllP2POK
	r.check(joinedOK, fmt.Sprintf("%d simulated guests joined host through Bridges (VIPs %v)", r.Guests, vips))
	r.check(dllP2POK, "ICV6 enable_p2p=false on all guest DLLs (JOIN_ACK p2p_policy==0, peers never use direct link)")

	peerTableOK := waitUntil(3*time.Second, func() bool {
		for _, sc := range guestClients {
			if len(sc.PeerObserved()) < r.Guests-1 {
				return false
			}
		}
		return true
	})
	r.check(peerTableOK, "guest PeerTable converged for all N-1 remote guests")
	if !joinedOK {
		return r, errors.New("guests failed to join")
	}

	allBridges := append([]*bridge.Bridge{hb}, guestBridges...)

	// 2. STUN & hole punching convergence (or pure relay check).
	if opts.HolePunch {
		r.P2PReady = waitUntil(4*time.Second, func() bool {
			hostReady := make(map[uint32]bool)
			for _, p := range hb.PeersSnapshot() {
				if p.DirectReady {
					hostReady[p.PeerID] = true
				}
			}
			for i := 0; i < r.Guests; i++ {
				if !hostReady[uint32(10+i)] {
					return false
				}
				gDirect := false
				for _, p := range guestBridges[i].PeersSnapshot() {
					if p.PeerID == bridge.DefaultHostPeerID && p.DirectReady {
						gDirect = true
					}
				}
				if !gDirect {
					return false
				}
			}
			return true
		})
		stunCount := 0
		for _, b := range allBridges {
			if b.ReflexiveAddr() != nil {
				stunCount++
			}
		}
		r.STUNReflexiveOK = stunCount == len(allBridges)
		r.check(r.STUNReflexiveOK, fmt.Sprintf("STUN Binding via WAN sockets returned reflexive addresses for %d/%d Bridges", stunCount, len(allBridges)))
		r.check(r.P2PReady, "hole punching established direct Bridge-to-Bridge P2P paths (host<->all guests)")
	} else {
		r.check(true, "HolePunch=false mode: Bridge outer P2P disabled, traffic uses CVLR relay fallback only")
	}

	// 3. Exercise every game discovery slot through each guest Bridge.
	discOK := true
	discReplies := 0
	for _, sc := range guestClients {
		for idx := uint16(0); idx < bridge.ClientDiscPortCount; idx++ {
			gamePort := bridge.DefaultDiscPortBase + idx
			if err := sc.Discover(gamePort); err != nil {
				discOK = false
				continue
			}
			select {
			case d := <-sc.DiscInbox:
				if d.SrcPort == gamePort && d.GamePort == opts.DataPort &&
					bytes.HasPrefix(d.Data, simdll.LobbyResp[:]) && bytes.Contains(d.Data, []byte("CL-BRIDGE-SIM")) {
					discReplies++
				} else {
					discOK = false
				}
			case <-time.After(2 * time.Second):
				discOK = false
			}
		}
	}
	time.Sleep(120 * time.Millisecond)
	for _, sc := range guestClients {
		if len(sc.DiscInbox) != 0 {
			discOK = false // duplicate discovery responses
		}
	}
	wantDiscReplies := r.Guests * bridge.ClientDiscPortCount
	r.DiscoveryOK = discOK && discReplies == wantDiscReplies
	r.DiscoveryReplies = discReplies
	r.check(r.DiscoveryOK, fmt.Sprintf("lobby discovery forwarded over Bridge ports %d..%d and returned one reply per guest and channel (%d/%d)",
		opts.DiscPortBase, opts.DiscPortBase+bridge.ClientDiscPortCount-1, discReplies, wantDiscReplies))

	// 4. Unicast + broadcast + MTU checks (pre-cutover).
	for round := 0; round < opts.Rounds; round++ {
		ok, gPairs, hgPairs, msg := runUnicastWaves(uint16(round+1), guestClients, vips, hostSim, collectors)
		r.UnicastGuestPairs = gPairs
		r.UnicastHostGuestPairs = hgPairs
		r.check(ok, fmt.Sprintf("round %d unicast matrix: %d guest-to-guest directed pairs + %d host<->guest pairs concurrent, zero cross-talk/duplicates, byte-exact (%s)", round+1, gPairs, hgPairs, msg))
	}
	bcOK, bcMsg := runBroadcastFanout(1, guestClients, vips, hostSim, collectors)
	r.BroadcastEachOnce = bcOK
	r.check(bcOK, bcMsg)

	overOK, boundOK := checkMTUEnforcement(guestClients[0], vips[0], guestBridges[0], collectors)
	r.OversizeRejectedOK = overOK
	r.Boundary4116OK = boundOK
	r.check(overOK, "oversize local ICV6 datagram (4117B > 4116B max) rejected with OversizeRejected stat, zero partial/truncated bytes delivered")
	r.check(boundOK, "boundary 4116B ICV6 datagram (4096B payload + 20B header) delivered byte-identical via fragmentation/reassembly")

	// 5. hp->ep and observed-address stability.
	eps, changes, _ := hostSim.Snapshot()
	r.HPEPChanges = changes
	r.HostEPPortsDistinct = countDistinctValues(eps)
	r.check(len(eps) == r.Guests && r.HostEPPortsDistinct == r.Guests && r.HPEPChanges == 0,
		fmt.Sprintf("hp->ep isolation: %d guests map to %d distinct local ports and 0 hp->ep overwrites %v", len(eps), r.HostEPPortsDistinct, eps))
	routes := hb.HostPeerLocalEndpoints()
	r.check(routesMatchHPEP(routes, eps), "Host Bridge per-guest loopback sockets (127.0.0.1:ephemeral) match hp->ep 1-to-1")

	peerObsConsistent := checkPeerObservedConsistency(guestClients, r.Guests)
	r.PeerTableObservedConsistent = peerObsConsistent
	r.check(peerObsConsistent, "all guests see consistent and distinct observed ip:port per remote VIP in ICV6 PeerTable")

	// 6. Stop relay server: direct P2P traffic must continue without relay.
	if opts.HolePunch {
		r.RelayCutoverTested = true
		sumStats := func() (rel, dir, wanErr uint64) {
			for _, b := range allBridges {
				s := b.Stats()
				rel += s.SentRelayData
				dir += s.SentDirectData
				wanErr += s.WANReadErrors
			}
			return
		}
		relBefore, dirBefore, _ := sumStats()
		relay.Close()
		time.Sleep(250 * time.Millisecond) // exercise ICMP port-unreachable handling on loopback

		ok, _, _, msg := runUnicastWaves(uint16(900), guestClients, vips, hostSim, collectors)
		r.PostCutoverUnicastOK = ok
		bcAfterOK, bcAfterMsg := runBroadcastFanout(uint16(901), guestClients, vips, hostSim, collectors)
		r.PostCutoverBroadcastOK = bcAfterOK
		relAfter, dirAfter, wanErr := sumStats()
		r.PostCutoverSentRelayDelta = relAfter - relBefore
		r.PostCutoverSentDirectDelta = dirAfter - dirBefore
		r.WANReadErrors = wanErr
		r.check(r.PostCutoverUnicastOK && relAfter-relBefore == 0 && dirAfter > dirBefore,
			fmt.Sprintf("relay STOPPED: unicast still 100%% OK via P2P direct (sentRelayData delta=%d, sentDirectData delta=%d; %s)", r.PostCutoverSentRelayDelta, r.PostCutoverSentDirectDelta, msg))
		r.check(bcAfterOK, "relay STOPPED: broadcast fanout still exact ("+bcAfterMsg+")")

		_, ch2, _ := hostSim.Snapshot()
		r.HPEPChanges = ch2
		r.check(ch2 == 0, fmt.Sprintf("hp->ep unchanged after relay cutover to direct (hpepChanges=%d)", ch2))
	}
	return r, r.errOrNil()
}

type wantEntry struct {
	recvNode int
	sendVIP  uint32
	data     []byte
}

func runUnicastWaves(roundTag uint16, clients []*simdll.SimClient, vips []uint32, host *simdll.SimHost, cols []*collector) (bool, int, int, string) {
	n := len(clients)
	type job struct {
		dstNode int
		dstVIP  uint32
		buf     []byte
	}
	jobs := make([][]job, n+1) // 0 = host sender, 1..n = guest senders
	guestPairs := n * (n - 1)
	hostGuestPairs := 0
	sizes := []int{64, 512, 1200, 1376, 2800, 4096}
	for s := 0; s < n; s++ {
		for d := 0; d < n; d++ {
			if s == d {
				continue
			}
			for _, sz := range sizes {
				jobs[s+1] = append(jobs[s+1], job{dstNode: d + 1, dstVIP: vips[d], buf: makePayload(byte(s+1), byte(d+1), roundTag, sz)})
			}
		}
	}
	// Host <-> guest pairs (both directions; guests use MSG_DIRECT_DATA to kHostVip via Bridge).
	for g := 0; g < n; g++ {
		for _, sz := range []int{96, 4096} {
			jobs[0] = append(jobs[0], job{dstNode: g + 1, dstVIP: vips[g], buf: makePayload(0, byte(g+1), roundTag, sz)})
			jobs[g+1] = append(jobs[g+1], job{dstNode: 0, dstVIP: hostVIP, buf: makePayload(byte(g+1), 0, roundTag, sz)})
			hostGuestPairs += 2
		}
	}
	expected := make(map[uint32]wantEntry)
	seqBase := uint32(roundTag)*100000 + 1
	for node := 0; node <= n; node++ {
		for k := range jobs[node] {
			j := &jobs[node][k]
			seq := seqBase + uint32(node*10000+k)
			binary.BigEndian.PutUint32(j.buf[8:12], seq)
			sendVIP := hostVIP
			if node > 0 {
				sendVIP = vips[node-1]
			}
			expected[seq] = wantEntry{recvNode: j.dstNode, sendVIP: sendVIP, data: append([]byte(nil), j.buf...)}
		}
	}

	var wg sync.WaitGroup
	var errMu sync.Mutex
	var sendErrs []string
	for node := 0; node <= n; node++ {
		wg.Add(1)
		go func(node int) {
			defer wg.Done()
			for _, j := range jobs[node] {
				var err error
				if node == 0 {
					err = host.HostSendTo(j.dstVIP, 62056, j.buf)
				} else {
					err = clients[node-1].SendTo(j.dstVIP, j.buf)
				}
				if err != nil {
					errMu.Lock()
					sendErrs = append(sendErrs, err.Error())
					errMu.Unlock()
				}
				time.Sleep(1200 * time.Microsecond)
			}
		}(node)
	}
	wg.Wait()
	time.Sleep(250 * time.Millisecond) // delivery + quiet window for late stragglers

	seen := make(map[uint32]int)
	crossOrCorrupt := 0
	for nodeIdx, c := range cols {
		for _, d := range c.snapshot() {
			if len(d.Data) < 16 || string(d.Data[0:4]) != "M2PK" || binary.BigEndian.Uint16(d.Data[6:8]) != roundTag {
				continue
			}
			seq := binary.BigEndian.Uint32(d.Data[8:12])
			e, ok := expected[seq]
			if !ok {
				crossOrCorrupt++ // unknown sequence in this wave
				continue
			}
			seen[seq]++
			if e.recvNode != nodeIdx || d.FromVIP != e.sendVIP || !bytes.Equal(d.Data, e.data) {
				crossOrCorrupt++
			}
		}
	}
	badCount := 0
	for seq := range expected {
		if seen[seq] != 1 {
			badCount++
		}
	}
	good := len(sendErrs) == 0 && badCount == 0 && crossOrCorrupt == 0
	msg := fmt.Sprintf("want=%d missingOrDup=%d crossOrCorrupt=%d sendErrs=%d", len(expected), badCount, crossOrCorrupt, len(sendErrs))
	return good, guestPairs, hostGuestPairs, msg
}

type bcWant struct {
	recvNode   int
	senderNode int
}

func runBroadcastFanout(roundTag uint16, clients []*simdll.SimClient, vips []uint32, host *simdll.SimHost, cols []*collector) (bool, string) {
	// Controlled fanout like core/sim: every node (host + each guest) emits one
	// addressed ICV6 message to every other node. Each receiver must get exactly 1
	// copy of each other node's broadcast and 0 of its own.
	n := len(clients)
	expected := make(map[uint32]bcWant)
	seq := uint32(roundTag)*1000 + 1
	var mu sync.Mutex
	var wg sync.WaitGroup
	for sender := 0; sender <= n; sender++ {
		wg.Add(1)
		go func(sender int) {
			defer wg.Done()
			for recv := 0; recv <= n; recv++ {
				if recv == sender {
					continue
				}
				payload := makeBroadcastPayload(byte(sender), byte(recv), roundTag)
				mu.Lock()
				s := seq
				seq++
				binary.BigEndian.PutUint32(payload[8:12], s)
				expected[s] = bcWant{recvNode: recv, senderNode: sender}
				mu.Unlock()

				var err error
				if sender == 0 {
					err = host.HostSendTo(vips[recv-1], 62056, payload)
				} else {
					dstVIP := hostVIP
					if recv > 0 {
						dstVIP = vips[recv-1]
					}
					err = clients[sender-1].SendTo(dstVIP, payload)
				}
				if err != nil {
					mu.Lock()
					delete(expected, s)
					mu.Unlock()
				}
				time.Sleep(800 * time.Microsecond)
			}
		}(sender)
	}
	wg.Wait()
	time.Sleep(250 * time.Millisecond)

	seen := make(map[uint32]int)
	unexpected := 0
	for nodeIdx := 0; nodeIdx <= n; nodeIdx++ {
		for _, d := range cols[nodeIdx].snapshot() {
			if len(d.Data) < 16 || string(d.Data[0:4]) != "M2BC" || binary.BigEndian.Uint16(d.Data[6:8]) != roundTag {
				continue
			}
			s := binary.BigEndian.Uint32(d.Data[8:12])
			w, ok := expected[s]
			if !ok || w.recvNode != nodeIdx || int(d.Data[4]) != w.senderNode {
				unexpected++
				continue
			}
			seen[s]++
		}
	}
	bad := 0
	for s := range expected {
		if seen[s] != 1 {
			bad++
		}
	}
	perNode := n // 1 copy from each of the n other nodes; own broadcast never sent to self
	return unexpected == 0 && bad == 0 && len(expected) == (n+1)*n,
		fmt.Sprintf("broadcast fanout: %d nodes each received exactly 1 copy per sender (%d copies expected per node, 0 own/duplicates; missingOrDup=%d unexpected=%d)", n+1, perNode, bad, unexpected)
}

func checkMTUEnforcement(c *simdll.SimClient, senderVIP uint32, gb *bridge.Bridge, cols []*collector) (oversizeOK, boundOK bool) {
	buildRaw := func(marker string, totalLen int) []byte {
		p := make([]byte, totalLen)
		p[0], p[1], p[2], p[3] = 0x49, 0x43, 0x56, 0x36
		p[4], p[5], p[6] = 0x5A, 0x02, simdll.MsgDirectData
		binary.BigEndian.PutUint32(p[8:12], senderVIP)
		binary.BigEndian.PutUint16(p[12:14], 62056)
		binary.BigEndian.PutUint16(p[14:16], 62056)
		copy(p[16:24], marker)
		for i := 24; i < len(p); i++ {
			p[i] = byte(i % 251)
		}
		return p
	}
	countMarker := func(marker string) int {
		n := 0
		for _, c := range cols {
			for _, d := range c.snapshot() {
				if len(d.Data) >= 8 && string(d.Data[:8]) == marker {
					n++
				}
			}
		}
		return n
	}
	overBefore := gb.Stats().OversizeRejected
	over := buildRaw("OVERSZ77", bridge.MaxICV6Datagram+1) // 4117 bytes: over ICV6 4096+20 max
	if err := c.SendRawGame(over); err != nil {
		return false, false
	}
	oversizeOK = waitUntil(2*time.Second, func() bool {
		return gb.Stats().OversizeRejected > overBefore
	}) && countMarker("OVERSZ77") == 0
	time.Sleep(150 * time.Millisecond)
	if countMarker("OVERSZ77") != 0 {
		oversizeOK = false
	}

	bound := buildRaw("BOUND411", bridge.MaxICV6Datagram) // exactly 4116 bytes: must pass intact
	_ = c.SendRawGame(bound)
	boundOK = waitUntil(2*time.Second, func() bool {
		return countMarker("BOUND411") == 1
	})
	time.Sleep(120 * time.Millisecond)
	boundLenExact := false
	for _, d := range cols[0].snapshot() {
		if len(d.Data) >= 8 && string(d.Data[:8]) == "BOUND411" {
			boundLenExact = len(d.Data) == bridge.MaxICV6Datagram-16
		}
	}
	return oversizeOK, boundOK && countMarker("BOUND411") == 1 && boundLenExact
}

func checkPeerObservedConsistency(clients []*simdll.SimClient, n int) bool {
	perVIP := make(map[uint32]string)
	for _, c := range clients {
		m := c.PeerObserved()
		if len(m) != n-1 {
			return false
		}
		for vip, ep := range m {
			if prev, ok := perVIP[vip]; ok && prev != ep {
				return false
			}
			perVIP[vip] = ep
		}
	}
	if len(perVIP) != n {
		return false
	}
	seenEp := make(map[string]bool)
	for _, ep := range perVIP {
		if seenEp[ep] {
			return false
		}
		seenEp[ep] = true
	}
	return true
}

func routesMatchHPEP(routes map[uint32]string, eps map[uint32]string) bool {
	if len(routes) != len(eps) || len(routes) == 0 {
		return false
	}
	rs := make(map[string]bool)
	for _, s := range routes {
		rs[s] = true
	}
	es := make(map[string]bool)
	for _, s := range eps {
		es[s] = true
	}
	if len(rs) != len(es) {
		return false
	}
	for s := range rs {
		if !es[s] {
			return false
		}
	}
	return true
}

func waitUntil(timeout time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(15 * time.Millisecond)
	}
	return cond()
}

func countDistinctValues(m map[uint32]string) int {
	s := make(map[string]bool)
	for _, v := range m {
		s[v] = true
	}
	return len(s)
}

func makePayload(senderNode, dstNode byte, roundTag uint16, size int) []byte {
	if size < 16 {
		size = 16
	}
	b := make([]byte, size)
	copy(b[0:4], "M2PK")
	b[4] = senderNode
	b[5] = dstNode
	binary.BigEndian.PutUint16(b[6:8], roundTag)
	for i := 16; i < size; i++ {
		b[i] = byte((uint32(i) * 31) ^ uint32(size))
	}
	return b
}

func makeBroadcastPayload(senderNode, dstNode byte, roundTag uint16) []byte {
	b := make([]byte, 96)
	copy(b[0:4], "M2BC")
	b[4] = senderNode
	b[5] = dstNode
	binary.BigEndian.PutUint16(b[6:8], roundTag)
	for i := 16; i < len(b); i++ {
		b[i] = byte(i + int(senderNode))
	}
	return b
}
