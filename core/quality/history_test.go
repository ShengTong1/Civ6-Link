package quality

import (
	"civlink/core/ipc"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func TestWindowPrivacyAndReset(t *testing.T) {
	h := History{}
	s := &ipc.Snapshot{Alive: true, PID: 4, HostAddress: "test.private", LastError: "token=54321", LogPath: "C:/Users/secret", Log: []string{"ICV6-AAAA"}, Peers: []ipc.Peer{{VIP: netip.MustParseAddr("192.168.1.1"), RealAddr: "2001:db8::1", LinkType: ipc.LinkP2P, State: ipc.PeerConnected}}}
	for i := 1; i <= 65; i++ {
		s.LastUpdate = time.Unix(int64(i), 0)
		s.Peers[0].RTT = i
		h.Observe(s)
		h.Observe(s)
	}
	row := h.Rows()[0]
	if row.P50 != "35 ms" || row.P95 != "62 ms" || row.Count != "60" {
		t.Fatal(row)
	}
	for _, bad := range []string{"test.private", "54321", "secret", "ICV6", "192.168", "db8"} {
		if strings.Contains(h.Summary(), bad) {
			t.Fatal(bad)
		}
	}
	s.Peers[0].LinkType = ipc.LinkRelay
	s.Peers[0].RTT = -1
	s.LastUpdate = time.Unix(66, 0)
	h.Observe(s)
	if h.Rows()[0].Changes != "1" || h.Rows()[0].RTT != "—" || h.Rows()[0].Count != "59" {
		t.Fatal(h.Summary())
	}
	s.HostEpoch++
	h.Observe(s)
	if h.Rows()[0].Changes != "0" || h.Rows()[0].Count != "0" {
		t.Fatal("epoch")
	}
	s.Alive = false
	h.Observe(s)
	if len(h.Rows()) != 0 {
		t.Fatal("expiry")
	}
}
func TestRejoin(t *testing.T) {
	h := History{}
	s := &ipc.Snapshot{Alive: true, LastUpdate: time.Now(), Peers: []ipc.Peer{{RealAddr: "a", RTT: 20}}}
	h.Observe(s)
	s.Peers = nil
	s.LastUpdate = s.LastUpdate.Add(time.Second)
	h.Observe(s)
	s.Peers = []ipc.Peer{{RealAddr: "a", RTT: 900}}
	s.LastUpdate = s.LastUpdate.Add(time.Second)
	h.Observe(s)
	if h.Rows()[0].Player != "玩家 02" || h.Rows()[0].P95 != "样本不足" {
		t.Fatal(h.Summary())
	}
}
