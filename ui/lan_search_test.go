package ui

import (
	"civlink/core/ipc"
	"testing"
	"time"
)

func TestLANSearch(t *testing.T) {
	for _, sel := range []nicSelection{{}, {Mode: "pinned", AdapterID: "{GUID}", IPv4: "192.168.1.5"}} {
		for _, input := range []string{"", "invalid input", "192.168.1.2:12345"} {
			cfg, err := buildLANConfig(false, true, input, sel)
			if err != nil || cfg.Role != "client" || cfg.Mode != "vlan_broadcast" || !cfg.VlanBroadcastFanout || cfg.HostAddress != "" || cfg.HostPort != 62056 || cfg.NICPolicy != sel.Mode || cfg.NICIPv4 != sel.IPv4 || cfg.NICAdapterID != sel.AdapterID {
				t.Fatalf("broadcast config %+v, %v", cfg, err)
			}
		}
	}
	if _, err := buildLANConfig(false, false, "", nicSelection{}); err == nil {
		t.Fatal("manual guest accepted empty input")
	}
	manual, err := buildLANConfig(false, false, "192.168.1.2:12345", nicSelection{})
	if err != nil || manual.Mode != "auto" || manual.HostAddress != "192.168.1.2" || manual.HostPort != 62056 {
		t.Fatalf("manual %+v, %v", manual, err)
	}
	// A manual target keeps the original GUI behaviour: fanout off, so an
	// unresolvable host is reported instead of broadcast to the subnet.
	if manual.VlanBroadcastFanout {
		t.Fatal("manual target kept broadcast fanout on")
	}
	host, err := buildLANConfig(true, true, "", nicSelection{})
	if err != nil || host.Role != "host" || host.Mode != "auto" {
		t.Fatalf("host %+v, %v", host, err)
	}
}

func TestDirectWarningRecovery(t *testing.T) {
	s := &ipc.Snapshot{PID: 123, DllVersion: 4<<8 | 2, LastUpdate: time.Now(), DllState: ipc.DllReady, Flags: ipc.FlagHooksActive | ipc.FlagSearching, LastError: "发送失败"}
	for _, want := range []string{"发送失败", ""} {
		s.LastError = want
		ready, msg, err := sessionStatus(s, 123, false)
		if err != nil || !ready || msg != want {
			t.Fatalf("status %v %q %v", ready, msg, err)
		}
		if _, msg, _ := sessionStatus(s, 123, true); msg != "" {
			t.Fatal("cloud status changed")
		}
	}
}
