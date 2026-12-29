package relay

import (
	"context"
	"net"
	"net/netip"
	"testing"

	"civlink/core/netx"
)

func TestPinnedRelayRouteCandidates(t *testing.T) {
	loopback := netip.MustParseAddr("127.0.0.1")
	iface, err := net.InterfaceByName("Loopback Pseudo-Interface 1")
	if err != nil {
		ifaces, listErr := net.Interfaces()
		if listErr != nil {
			t.Fatal(listErr)
		}
		for _, candidate := range ifaces {
			if candidate.Flags&net.FlagLoopback != 0 {
				iface = &candidate
				break
			}
		}
	}
	if iface == nil {
		t.Fatal("missing loopback interface")
	}
	nic := &netx.ResolvedNIC{IPv4: loopback, IfIndex4: uint32(iface.Index)}
	first := netip.MustParseAddr("192.0.2.1")
	socket, err := openSocketForTargets(context.Background(), []netip.Addr{first, loopback}, 34800, false, nic)
	if err != nil {
		t.Fatal(err)
	}
	defer socket.Close()
	if socket.remote.Addr() != loopback || socket.nic != nic {
		t.Fatalf("fallback escaped selected NIC: %v", socket.remote)
	}
	socket, err = openSocketForTargets(context.Background(), []netip.Addr{first}, 34800, false, nic)
	if err == nil {
		socket.Close()
		t.Fatal("pinned route mismatch was accepted")
	}
}

func TestBridgeRecordsGameSendError(t *testing.T) {
	c := &Client{}
	c.forwardICV6(ICRLFrame{})
	s := c.Snapshot().Socket
	if s.GameSendErrors != 1 || s.LastGameSendError == "" {
		t.Fatalf("missing bridge error: %+v", s)
	}
}
