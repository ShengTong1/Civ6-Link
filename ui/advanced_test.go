package ui

import (
	"civlink/core/inject"
	"civlink/core/ipc"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

// jsonWithForeign marshals c and adds the given extra top-level fields so a
// test can place an unmodeled field (e.g. debug_block_p2p) on disk the way an
// external editor would.
func jsonWithForeign(c inject.Config, extra map[string]any) []byte {
	var m map[string]any
	b, _ := json.Marshal(c)
	if err := json.Unmarshal(b, &m); err != nil {
		panic(err)
	}
	for k, v := range extra {
		m[k] = v
	}
	out, _ := json.MarshalIndent(m, "", "  ")
	return append(out, '\n')
}

func newReloadSession(t *testing.T, c inject.Config) *playSession {
	return &playSession{
		request: startRequest{direct: c},
		game:    inject.Game{Exe: filepath.Join(t.TempDir(), "dummy.exe")},
		process: windows.CurrentProcess(),
	}
}

func TestReloadSnapshotOwnership(t *testing.T) {
	c := inject.DefaultConfig()
	c.Role = "host"
	s := newReloadSession(t, c)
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

// TestAuditForeignField reproduces the round-3 audit P1-1 case: a foreign
// field (debug_block_p2p) placed on disk by an external editor must survive a
// hot reload even though the in-memory Go Config does not model it.
func TestAuditForeignField(t *testing.T) {
	c := inject.DefaultConfig()
	c.Role = "host"
	s := newReloadSession(t, c)
	path := inject.ConfigPath(s.game.Exe)
	if err := os.WriteFile(path, jsonWithForeign(c, map[string]any{"debug_block_p2p": true}), 0600); err != nil {
		t.Fatal(err)
	}
	next, err := (playOptions{Log: 3}).reload(c, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.writeDirect(next); err != nil {
		t.Fatal(err)
	}
	var read map[string]any
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &read); err != nil {
		t.Fatal(err)
	}
	if dbp, ok := read["debug_block_p2p"]; !ok || dbp != true {
		t.Fatalf("foreign field debug_block_p2p lost after reload: %v", read)
	}
	if read["config_seq"].(float64) != float64(next.ConfigSeq) {
		t.Fatalf("config_seq not updated: %v", read)
	}
}

// TestReloadPreservesForeignFieldsOnSubsequentWrites verifies a foreign field
// survives across multiple reloads once the session owns the config.
func TestReloadPreservesForeignFieldsOnSubsequentWrites(t *testing.T) {
	c := inject.DefaultConfig()
	c.Role = "client"
	c.HostAddress = "192.168.1.5"
	c.HostPort = 62056
	s := newReloadSession(t, c)
	path := inject.ConfigPath(s.game.Exe)
	if err := os.WriteFile(path, jsonWithForeign(c, map[string]any{"debug_drop_direct": true}), 0600); err != nil {
		t.Fatal(err)
	}
	next, err := (playOptions{Log: 3}).reload(c, "192.168.1.5", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.writeDirect(next); err != nil {
		t.Fatal(err)
	}
	s.request.direct = next
	next2, err := (playOptions{Log: 1}).reload(next, "192.168.1.9", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.writeDirect(next2); err != nil {
		t.Fatal(err)
	}
	s.request.direct = next2
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var read map[string]any
	if err := json.Unmarshal(b, &read); err != nil {
		t.Fatal(err)
	}
	if ddd, ok := read["debug_drop_direct"]; !ok || ddd != true {
		t.Fatalf("foreign field debug_drop_direct lost across reloads: %v", read)
	}
	if read["host_address"] != "192.168.1.9" {
		t.Fatalf("host_address not updated: %v", read)
	}
}

// TestReloadRejectsOmittedDefaultField verifies the raw-digest ownership check
// catches an external program dropping a default field (a change the modeled
// comparison alone cannot see because the default value matches).
func TestReloadRejectsOmittedDefaultField(t *testing.T) {
	c := inject.DefaultConfig()
	c.Role = "host"
	s := newReloadSession(t, c)
	path := inject.ConfigPath(s.game.Exe)
	if err := os.WriteFile(path, jsonWithForeign(c, nil), 0600); err != nil {
		t.Fatal(err)
	}
	next, err := (playOptions{Log: 3}).reload(c, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.writeDirect(next); err != nil {
		t.Fatal(err)
	}
	s.request.direct = next
	var m map[string]any
	b, _ := os.ReadFile(path)
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	delete(m, "enable_p2p")
	out, _ := json.MarshalIndent(m, "", "  ")
	if err := os.WriteFile(path, append(out, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	next2, err := (playOptions{Log: 2}).reload(next, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.writeDirect(next2); err == nil {
		t.Fatal("expected rejection after a default field was dropped externally")
	}
}

// TestReloadRejectsReplacedFile verifies a full replacement of the config file
// (even with identical modeled fields) is detected via the raw digest.
func TestReloadRejectsReplacedFile(t *testing.T) {
	c := inject.DefaultConfig()
	c.Role = "host"
	s := newReloadSession(t, c)
	path := inject.ConfigPath(s.game.Exe)
	if err := os.WriteFile(path, jsonWithForeign(c, nil), 0600); err != nil {
		t.Fatal(err)
	}
	next, err := (playOptions{Log: 3}).reload(c, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.writeDirect(next); err != nil {
		t.Fatal(err)
	}
	s.request.direct = next
	if err := os.WriteFile(path, jsonWithForeign(next, map[string]any{"debug_drop_direct": true}), 0600); err != nil {
		t.Fatal(err)
	}
	next2, err := (playOptions{Log: 2}).reload(next, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.writeDirect(next2); err == nil {
		t.Fatal("expected rejection after the file was replaced externally")
	}
}

// TestWriteConfigRecordsDigest verifies the new-session takeover path writes
// the merged config (foreign fields kept) and records the digest of exactly
// what it wrote, so the next hot reload accepts the untouched file.
func TestWriteConfigRecordsDigest(t *testing.T) {
	c := inject.DefaultConfig()
	c.Role = "host"
	s := newReloadSession(t, c)
	path := inject.ConfigPath(s.game.Exe)
	if err := os.WriteFile(path, jsonWithForeign(c, map[string]any{"debug_block_p2p": true}), 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.writeConfig(s.game.Exe, c); err != nil {
		t.Fatal(err)
	}
	onDisk, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if s.configDigest != inject.RawDigest(onDisk) {
		t.Fatal("digest does not describe the written bytes")
	}
	var read map[string]any
	if err := json.Unmarshal(onDisk, &read); err != nil {
		t.Fatal(err)
	}
	if read["debug_block_p2p"] != true {
		t.Fatalf("takeover dropped the foreign field: %v", read)
	}
	next, err := (playOptions{Log: 3}).reload(c, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.writeDirect(next); err != nil {
		t.Fatalf("reload rejected its own untouched config: %v", err)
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
	if err != nil || next.Mode != "auto" || next.VlanBroadcastFanout {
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
