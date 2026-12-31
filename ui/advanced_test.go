package ui

import (
	"civlink/core/inject"
	"civlink/core/ipc"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

func TestReloadSnapshotOwnership(t *testing.T) {
	c := inject.DefaultConfig()
	c.Role = "host"
	s := playSession{request: startRequest{direct: c}, game: inject.Game{Exe: filepath.Join(t.TempDir(), "dummy.exe")}, process: windows.CurrentProcess()}
	path := inject.ConfigPath(s.game.Exe)
	if err := inject.WriteConfig(path, c); err != nil {
		t.Fatal(err)
	}
	next, err := (playOptions{Log: 3}).reload(c, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.writeDirect(next); err != nil {
		t.Fatal(err)
	}
	if err = s.writeDirect(next); err == nil {
		t.Fatal("overwrote a changed configuration")
	}
	s.request.direct = next
	s.request.cloud = true
	if err = s.writeDirect(next); err == nil {
		t.Fatal("cloud session accepted direct update")
	}
}

func TestSessionDetails(t *testing.T) {
	s := &ipc.Snapshot{ConfigSeq: 42, Peers: []ipc.Peer{{IsHost: true, State: ipc.PeerConnected, RTT: 33}}, Log: []string{"example"}}
	for _, part := range []string{"#42", "已连接", "33 ms", "example"} {
		if !strings.Contains(describeSession(s), part) {
			t.Error(part)
		}
	}
}

func TestSavedDirect(t *testing.T) {
	for _, tt := range []struct {
		tab          int
		host, search bool
		input, want  string
		bad          bool
	}{
		{lanTab, false, true, "ignored", "", false}, {lanTab, true, false, "ignored", "", false},
		{lanTab, false, false, "192.168.1.5:62056", "192.168.1.5", false},
		{ipv6Tab, false, false, "2001:db8::1", "2001:db8::1", false},
		{ipv6Tab, false, false, "192.168.1.5", "", true}, {cloudTab, true, false, "ignored", "", true},
	} {
		p, err := directChoice(tt.tab, tt.host, tt.search, tt.input)
		if (err != nil) != tt.bad || p.Address != tt.want {
			t.Fatal(p, err)
		}
	}
}

func TestPlayOptions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "play.json")
	o := loadPlayOptions(path)
	if !o.Auto || !o.Patch || !o.P2P || o.Log != 2 || o.MTU {
		t.Fatal(o)
	}
	o.Auto = false
	o.Patch = false
	o.MTU = true
	o.Log = 3
	if err := o.save(path); err != nil || loadPlayOptions(path) != o {
		t.Fatal(err)
	}
	for _, cloud := range []bool{false, true} {
		c := inject.DefaultConfig()
		if cloud {
			c.Transport = "cloud"
			c.VlanBroadcastFanout = false
		}
		o.apply(&c)
		if c.EnableP2P == cloud || c.EnableEnginePatch || !c.MtuClamp1200 || c.LogLevel != 3 || (cloud && c.VlanBroadcastFanout) {
			t.Fatal(c)
		}
	}
	if err := os.WriteFile(path, []byte(`{"Log":4}`), 0600); err != nil {
		t.Fatal(err)
	}
	if loadPlayOptions(path).Log != 2 {
		t.Fatal("invalid level")
	}
}
func TestLiveTarget(t *testing.T) {
	c, err := buildLANConfig(false, false, "192.168.1.2", nicSelection{Mode: "pinned", AdapterID: "A", IPv4: "192.168.1.4"})
	if err != nil {
		t.Fatal(err)
	}
	o := playOptions{Log: 1}
	next, err := o.reload(c, "192.168.1.3", false)
	if err != nil || next.ConfigSeq != c.ConfigSeq+1 || next.HostAddress != "192.168.1.3" || next.NICIPv4 != c.NICIPv4 || next.EnableP2P || next.LogLevel != 1 {
		t.Fatal(next, err)
	}
	next, err = o.reload(next, "", true)
	if err != nil || next.Mode != "vlan_broadcast" || next.HostAddress != "" || !next.VlanBroadcastFanout {
		t.Fatal(next, err)
	}
	next, err = o.reload(next, "192.168.1.5", false)
	if err != nil || next.Mode != "auto" {
		t.Fatal(next, err)
	}
	if _, err = o.reload(c, "", false); err == nil {
		t.Fatal("empty")
	}
	c.Mode = "ipv6"
	if _, err = o.reload(c, "192.168.1.5", false); err == nil {
		t.Fatal("v4")
	}
	if _, err = o.reload(c, "2001:db8::5", false); err != nil {
		t.Fatal(err)
	}
	c.Transport = "cloud"
	if _, err = o.reload(c, "", true); err == nil {
		t.Fatal("cloud")
	}
}
func TestCloudDiscoveryHint(t *testing.T) {
	s := &ipc.Snapshot{Flags: ipc.FlagSearching}
	if cloudHint(s, false) == "" {
		t.Fatal("search")
	}
	s.Flags = ipc.FlagLobbyActive
	if cloudHint(s, true) == "" {
		t.Fatal("host")
	}
	s.LastError = "云中继仅支持前四个发现端口"
	if cloudHint(s, false) != s.LastError {
		t.Fatal("warning")
	}
	s.Flags = 0
	s.LastError = ""
	if cloudHint(s, false) != "" {
		t.Fatal("stale")
	}
}
