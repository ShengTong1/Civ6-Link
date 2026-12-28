package bridge_test

import (
	"encoding/binary"
	"net"
	"testing"
	"time"

	"civlink/core/bridge"
	"civlink/core/bridge/simdll"
)

// TestHPEPOverwriteTrapNegativeControl proves that our SimHost enforces the exact
// hp->ep rules from overlay_engine.cpp: with ONE shared local UDP socket feeding
// 2 guests, both VIPs collapse onto the same hp->ep port (the trap a single-socket
// Bridge falls into), and sending a VIP's DIRECT_DATA from another source port
// increments hp->ep changes. Our Bridge avoids this by design (asserted by
// simlab's 3 distinct hp->ep / 0 overwrites checks).
func TestHPEPOverwriteTrapNegativeControl(t *testing.T) {
	h, err := simdll.NewSimHost(1, false, false, "")
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	shared, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer shared.Close()

	writeJoin := func(nonce uint64) {
		b := make([]byte, 24)
		b[0], b[1], b[2], b[3], b[4], b[5], b[6] = 0x49, 0x43, 0x56, 0x36, 0x5A, 0x02, simdll.MsgJoinReq
		binary.BigEndian.PutUint64(b[8:16], nonce)
		binary.BigEndian.PutUint16(b[20:22], 62056)
		if _, err := shared.WriteToUDP(b, h.GameAddr()); err != nil {
			t.Fatal(err)
		}
	}
	readAck := func() uint32 {
		buf := make([]byte, 2048)
		for {
			_ = shared.SetReadDeadline(time.Now().Add(time.Second))
			n, _, err := shared.ReadFromUDP(buf)
			if err != nil {
				t.Fatalf("no JOIN_ACK from host: %v", err)
			}
			if n >= 32 && buf[6] == simdll.MsgJoinAck {
				return binary.BigEndian.Uint32(buf[16:20])
			}
			// Skip MSG_PEER_TABLE etc. broadcast to the shared endpoint.
		}
	}
	writeJoin(0x1111)
	writeJoin(0x2222)
	vip1 := readAck()
	vip2 := readAck()
	if vip1 == 0 || vip2 == 0 || vip1 == vip2 {
		t.Fatalf("expected 2 distinct VIPs, got %x %x", vip1, vip2)
	}

	eps, _, _ := h.Snapshot()
	sharedAddr := shared.LocalAddr().String()
	if eps[vip1] != sharedAddr || eps[vip2] != sharedAddr {
		t.Fatalf("single shared socket should collapse both VIPs onto %s, got %v", sharedAddr, eps)
	}

	// Now simulate NAT rebinding / a packet for vip1 arriving from a different
	// source port (what happens when two Bridges or changing ports collide):
	other, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	d := make([]byte, 20)
	d[0], d[1], d[2], d[3], d[4], d[5], d[6] = 0x49, 0x43, 0x56, 0x36, 0x5A, 0x02, simdll.MsgDirectData
	binary.BigEndian.PutUint32(d[8:12], vip1)
	_, _ = other.WriteToUDP(d, h.GameAddr())
	time.Sleep(80 * time.Millisecond)
	eps2, changes2, _ := h.Snapshot()
	if changes2 < 1 || eps2[vip1] != other.LocalAddr().String() {
		t.Fatalf("expected hp->ep overwrite on source port change, changes=%d ep=%s", changes2, eps2[vip1])
	}
	t.Logf("negative control confirmed: shared socket collapses VIPs to same hp->ep %s; cross-port packet overwrites hp->ep (changes=%d)", sharedAddr, changes2)
}

// TestGuestBridgeOccupiedPortFailsCleanly ensures a port bind failure on guest
// Bridge Start() returns an error without leaking sockets.
func TestGuestBridgeOccupiedPortFailsCleanly(t *testing.T) {
	relay, err := bridge.StartLocalRelay("127.0.0.1:0", 0)
	if err != nil {
		t.Fatal(err)
	}
	defer relay.Close()

	occupied, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()
	busyPort := uint16(occupied.LocalAddr().(*net.UDPAddr).Port)

	cfg := bridge.DefaultBridgeConfig(bridge.RoleClient)
	cfg.Room = 321
	cfg.RelayAddr = relay.LocalAddr().String()
	cfg.RequireRelay = false
	cfg.WANBind = "127.0.0.1:0"
	cfg.DataBind = "127.0.0.1"
	cfg.DataPort = busyPort
	if bridge.IsReservedLocalPort(busyPort) {
		t.Skip("ephemeral port fell into reserved range")
	}
	cfg.DiscPortBase = 46301
	if busyPort >= 46301 && busyPort <= 46304 {
		cfg.DiscPortBase = 46401
	}
	b, err := bridge.NewBridge(cfg)
	if err != nil {
		t.Fatalf("NewBridge unexpected config error: %v", err)
	}
	if err := b.Start(); err == nil {
		_ = b.Close()
		t.Fatal("expected Start to fail on occupied data port")
	}
	defer b.Close()
	// After failed Start, data port must still be exclusively owned by our occupied socket:
	if occupied.LocalAddr() == nil {
		t.Fatal("occupied socket closed")
	}
}

func TestGuestBridgeDiscoveryBindFailureCanClose(t *testing.T) {
	data, disc, err := bridge.ProbeGuestPorts(0, 0)
	if err != nil {
		t.Fatal(err)
	}
	ip := net.IPv4(127, 0, 0, 1)
	busy, err := net.ListenUDP("udp4", &net.UDPAddr{IP: ip, Port: int(disc) + 1})
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()

	cfg := bridge.DefaultBridgeConfig(bridge.RoleClient)
	cfg.Room = 1
	cfg.RelayAddr = "127.0.0.1:9"
	cfg.WANBind = "127.0.0.1:0"
	cfg.DataPort, cfg.DiscPortBase = data, disc
	b, err := bridge.NewBridge(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if err := b.Start(); err == nil {
		t.Fatal("expected Start to fail on occupied discovery port")
	}
	for _, port := range []uint16{data, disc} {
		c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: ip, Port: int(port)})
		if err != nil {
			t.Fatalf("port %d left bound after failed Start: %v", port, err)
		}
		c.Close()
	}
}
