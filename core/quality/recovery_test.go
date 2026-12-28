package quality

import (
	"civlink/core/ipc"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func TestFourHourSession(t *testing.T) {
	var h History
	s := &ipc.Snapshot{Alive: true}
	for i := 0; i < 7; i++ {
		s.Peers = append(s.Peers, ipc.Peer{VIP: netip.AddrFrom4([4]byte{192, 0, 2, byte(i + 1)}), LinkType: ipc.LinkP2P, State: ipc.PeerConnected, RTT: 40})
	}
	for i := 0; i < 14400; i++ {
		s.LastUpdate = time.Unix(int64(i), 0)
		if i%100 == 0 {
			s.Peers[0].LinkType = ipc.LinkRelay
			s.Peers[0].RealAddr = "relay"
		} else {
			s.Peers[0].LinkType = ipc.LinkP2P
			s.Peers[0].RealAddr = "direct"
		}
		h.Observe(s)
	}
	if len(h.events) != 40 || len(h.rows) != 7 || len(h.rows[0].values) != 60 || h.rows[0].switches != 287 || h.rows[1].switches != 0 {
		t.Fatal(h.Summary())
	}
	if strings.Contains(h.Summary(), "relay") {
		t.Fatal("raw address leak")
	}
}
