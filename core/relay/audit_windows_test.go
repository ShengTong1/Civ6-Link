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
