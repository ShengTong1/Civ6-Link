package quality

import (
	"civlink/core/ipc"
	"strings"
	"testing"
	"time"
)

func TestOverlayCounters(t *testing.T) {
	h := History{}
	s := ipc.Snapshot{Alive: true, LastUpdate: time.Now(), Flags: ipc.FlagHostConnected, HostRTT: -1, Direct: 402, Relayed: 56, Fanout: 11, Dropped: 3}
	h.Observe(&s)
	for _, want := range []string{"房主 RTT —", "直连 402", "中继 56", "发现分发 11", "本地丢弃 3"} {
		if !strings.Contains(h.Overlay(), want) || !strings.Contains(h.Summary(), want) {
			t.Fatal(want, h.Summary())
		}
	}
	s.Role = 1
	s.HostEpoch++
	s.Direct = 0
	h.Observe(&s)
	if strings.Contains(h.Overlay(), "RTT") || strings.Contains(h.Summary(), "402") {
		t.Fatal(h.Summary())
	}
	s.Alive = false
	h.Observe(&s)
	if strings.Contains(h.Summary(), "本地丢弃") || strings.Contains(h.Overlay(), "中继 56") {
		t.Fatal("stale counters")
	}
}
