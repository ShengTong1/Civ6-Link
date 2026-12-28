package quality

import (
	"civlink/core/ipc"
	"fmt"
	"time"
)

// Demo is synthetic and never mixed with live data.
func Demo(t time.Time) History {
	var h History
	for i := 0; i < 60; i++ {
		s := &ipc.Snapshot{Alive: true, Flags: ipc.FlagHostConnected, HostRTT: 32, Direct: uint64(i * 9), Relayed: uint64(max(0, i-36) * 3), Fanout: 4, Dropped: 2, LastUpdate: t.Add(time.Duration(i-59) * time.Second)}
		for j, base := range []int{22, 44, 67} {
			p := ipc.Peer{RealAddr: fmt.Sprint(j), LinkType: ipc.LinkP2P, State: ipc.PeerConnected, RTT: base + (i*7+j)%9, LastSeen: time.Duration(i%5) * 100 * time.Millisecond}
			if j == 1 && i >= 22 && i <= 29 {
				p.RTT += 135
			}
			if j == 2 && i >= 36 {
				p.LinkType = ipc.LinkRelay
			}
			if j == 2 && i == 35 {
				p.State = ipc.PeerTimeout
				p.RTT = -1
				p.LastSeen = 4 * time.Second
			}
			s.Peers = append(s.Peers, p)
		}
		h.Observe(s)
	}
	return h
}
