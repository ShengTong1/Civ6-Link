package relay

import (
	"civlink/core/netx"
	"context"
	"golang.org/x/sys/windows"
	"net"
	"net/netip"
	"testing"
	"time"
)

func TestLocalPipeMode(t *testing.T) {
	if localPipeFlags&windows.PIPE_REJECT_REMOTE_CLIENTS != 0 || localPipeMode&windows.PIPE_REJECT_REMOTE_CLIENTS == 0 {
		t.Fatal("remote clients must be rejected in pipe mode")
	}
}

func TestHandshakeBlackhole(t *testing.T) {
	server, endpoint := listenTest(t, ServerConfig{RoomCapacity: 4})
	dst := netip.MustParseAddrPort(endpoint)
	interfaces, err := net.Interfaces()
	if err != nil {
		t.Fatal(err)
	}
	var nic *netx.ResolvedNIC
	for _, iface := range interfaces {
		if iface.Flags&net.FlagLoopback != 0 {
			nic = &netx.ResolvedNIC{IPv4: dst.Addr(), IPv6: netip.IPv6Loopback(), IfIndex4: uint32(iface.Index), IfIndex6: uint32(iface.Index)}
			break
		}
	}
	if nic == nil {
		t.Fatal("missing loopback")
	}
	for _, ip := range []string{"127.0.0.2", "::1"} {
		t.Run(ip, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			black := netip.MustParseAddr(ip)
			sink, err := net.ListenUDP("udp", net.UDPAddrFromAddrPort(netip.AddrPortFrom(black, dst.Port())))
			if err != nil {
				t.Fatal(err)
			}
			defer sink.Close()
			s, err := openSocketForTargets(ctx, []netip.Addr{black, dst.Addr()}, dst.Port(), false, nic)
			if err != nil {
				t.Fatal(err)
			}
			if s.remote.Addr() != black || s.nic != nic {
				s.Close()
				t.Fatal("blackhole was skipped")
			}
			id := requestID(randomID())
			body := make([]byte, handshakeSize(Create))
			copy(body, id[:])
			key := server.cfg.Admin
			a := attempt{kind: Create, id: id, socket: s, body: body, request: derive(key, "request/client"), response: derive(key, "request/server")}
			defer func() { a.socket.Close() }()
			if _, err := a.exchange(ctx); err != nil || a.socket.remote != dst || a.id != id || a.socket.nic != nic {
				t.Fatalf("rotation %v %v", a.socket.remote, err)
			}
		})
	}
}

// startDelayedServer starts a relay server on a loopback address that delays
// every outgoing datagram by delay, modelling a slow but reachable candidate
// whose cookie challenge arrives after the first 250 ms probing slice. The
// returned address has the chosen port; the caller starts its own server on
// the same port on another loopback address if it needs a second candidate.
func startDelayedServer(t *testing.T, addr netip.AddrPort, delay time.Duration) (netip.AddrPort, func()) {
	t.Helper()
	conn, err := net.ListenUDP("udp", net.UDPAddrFromAddrPort(addr))
	if err != nil {
		t.Fatal(err)
	}
	bound := conn.LocalAddr().(*net.UDPAddr).AddrPort()
	server := newTestServer(t, ServerConfig{RoomCapacity: 4})
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		buf := make([]byte, 65536)
		for {
			_ = conn.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
			n, from, err := conn.ReadFromUDPAddrPort(buf)
			if err != nil {
				select {
				case <-stop:
					return
				default:
					continue
				}
			}
			out := server.handle(buf[:n], from, time.Now())
			if len(out) == 0 {
				continue
			}
			packet := append([]byte(nil), out[0].raw...)
			to := out[0].to
			go func() {
				time.Sleep(delay)
				_, _ = conn.WriteToUDPAddrPort(packet, to)
			}()
		}
	}()
	return bound, func() { close(stop); conn.Close(); <-done }
}
// TestHandshakeSlowFirstCandidate is the P1-3 acceptance: the first resolved
// address replies with a valid cookie challenge only after 350 ms (longer
// than one 250 ms slice) and the second address blackholes. The handshake
// must still succeed via the slow first address, keeping its endpoint and
// request ID from the first confirmed response onward.
func TestHandshakeSlowFirstCandidate(t *testing.T) {
	slowAddr := netip.MustParseAddr("127.0.0.2")
	_, endpoint := listenTest(t, ServerConfig{RoomCapacity: 4})
	dst := netip.MustParseAddrPort(endpoint)
	interfaces, err := net.Interfaces()
	if err != nil {
		t.Fatal(err)
	}
	var nic *netx.ResolvedNIC
	for _, iface := range interfaces {
		if iface.Flags&net.FlagLoopback != 0 {
			nic = &netx.ResolvedNIC{IPv4: dst.Addr(), IPv6: netip.IPv6Loopback(), IfIndex4: uint32(iface.Index), IfIndex6: uint32(iface.Index)}
			break
		}
	}
	if nic == nil {
		t.Fatal("missing loopback")
	}
	slow := netip.AddrPortFrom(slowAddr, dst.Port())
	if _, stop := startDelayedServer(t, slow, 350*time.Millisecond); stop != nil {
		defer stop()
	}
	// The second candidate is a blackhole: a socket that receives and never
	// answers.
	black := netip.MustParseAddr("127.0.0.3")
	sink, err := net.ListenUDP("udp", net.UDPAddrFromAddrPort(netip.AddrPortFrom(black, dst.Port())))
	if err != nil {
		t.Fatal(err)
	}
	defer sink.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	s, err := openSocketForTargets(ctx, []netip.Addr{slowAddr, black}, dst.Port(), false, nic)
	if err != nil {
		t.Fatal(err)
	}
	id := requestID(randomID())
	body := make([]byte, handshakeSize(Create))
	copy(body, id[:])
	key := Credential{42}
	a := attempt{kind: Create, id: id, socket: s, body: body, request: derive(key, "request/client"), response: derive(key, "request/server")}
	defer func() { a.socket.Close(); a.closeCandidates() }()
	state, err := a.exchange(ctx)
	if err != nil {
		t.Fatalf("handshake failed: %v", err)
	}
	if a.socket.remote != slow {
		t.Fatalf("handshake settled on %v, want slow first candidate %v", a.socket.remote, slow)
	}
	if a.id != id {
		t.Fatalf("request id changed: %v != %v", a.id, id)
	}
	if state.PeerID == 0 || state.PeerID != state.HostPeerID {
		t.Fatalf("unexpected session %+v", state)
	}
}