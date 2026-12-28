package ui

import (
	"civlink/core/inject"
	"civlink/core/netx"
	"net/netip"
	"path/filepath"
	"testing"
)

func TestNICSelectionAutoUnchanged(t *testing.T) {
	// Auto selection must leave the inject config untouched (backward compatible).
	c := inject.DefaultConfig()
	c.NICPolicy = "pinned"
	c.NICAdapterID = "{STALE}"
	applyNICToInjectConfig(&c, nicSelection{})
	if c.NICPolicy != "" || c.NICAdapterID != "" || c.NICIPv4 != "" || c.NICIPv6 != "" {
		t.Fatalf("auto must clear NIC fields: %+v", c)
	}
	if !(nicSelection{}).IsAuto() || !(nicSelection{Mode: "auto"}).IsAuto() {
		t.Fatal("empty/auto must be auto")
	}
}

func TestNICSelectionPinnedApplied(t *testing.T) {
	c := inject.DefaultConfig()
	sel := nicSelection{Mode: "pinned", AdapterID: "{GUID}", IPv4: "192.168.1.10", IPv6: "fe80::1"}
	applyNICToInjectConfig(&c, sel)
	if c.NICPolicy != "pinned" || c.NICAdapterID != "{GUID}" || c.NICIPv4 != "192.168.1.10" || c.NICIPv6 != "fe80::1" {
		t.Fatalf("pinned not applied: %+v", c)
	}
	if err := c.Validate(); err != nil {
		t.Fatalf("applied pinned config must validate: %v", err)
	}
}

func TestNICSelectionPersist(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nic.json")
	// Missing file -> auto.
	if s := loadNICSelection(path); !s.IsAuto() {
		t.Fatalf("missing file must load auto, got %+v", s)
	}
	sel := nicSelection{Mode: "pinned", AdapterID: "{G}", IPv4: "10.0.0.5"}
	if err := saveNICSelection(path, sel); err != nil {
		t.Fatal(err)
	}
	got := loadNICSelection(path)
	if got.Mode != "pinned" || got.AdapterID != "{G}" || got.IPv4 != "10.0.0.5" {
		t.Fatalf("roundtrip mismatch: %+v", got)
	}
}

func TestResolveNICSelectionAuto(t *testing.T) {
	r, err := resolveNICSelection(nicSelection{})
	if err != nil || r != nil {
		t.Fatalf("auto must resolve to nil,nil; got %+v,%v", r, err)
	}
}

func TestResolveNICSelectionMissingAdapter(t *testing.T) {
	_, err := resolveNICSelection(nicSelection{Mode: "pinned"})
	if err == nil {
		t.Fatal("pinned without adapter must error")
	}
}

func TestNICOptionLabel(t *testing.T) {
	a := netx.SessionAdapter{
		Name: "以太网", Desc: "Intel I219", Up: true, Virtual: false,
		Addrs: []netx.SessionAddr{
			{Addr: netip.MustParseAddr("192.168.1.10"), PrefixLen: 24, DADOK: true},
			{Addr: netip.MustParseAddr("fe80::1"), PrefixLen: 64, DADOK: true},
		},
	}
	lbl := nicOptionLabel(a)
	for _, want := range []string{"以太网", "Intel I219", "v4:192.168.1.10", "v6:fe80::1"} {
		if !contains(lbl, want) {
			t.Fatalf("label %q missing %q", lbl, want)
		}
	}
	// Virtual adapter marked.
	a.Virtual = true
	a.VirtualName = "Tailscale"
	if !contains(nicOptionLabel(a), "虚拟卡:Tailscale") {
		t.Fatalf("virtual tag missing: %q", nicOptionLabel(a))
	}
	// Down adapter marked.
	a.Up = false
	if !contains(nicOptionLabel(a), "未启用") {
		t.Fatalf("down tag missing: %q", nicOptionLabel(a))
	}
}

func TestNICStatusText(t *testing.T) {
	if s := nicStatusText(nil); !contains(s, "旧版") {
		t.Fatalf("nil view should mention old DLL: %q", s)
	}
	if s := nicStatusText(&ipcSnapshotView{NICAvailable: false}); !contains(s, "旧版") {
		t.Fatalf("unavailable should mention old DLL: %q", s)
	}
	v := &ipcSnapshotView{NICAvailable: true, NICMode: 1, NICStatus: 1, NICIfIndex4: 5, NICIfIndex6: 6, NICDrops: 3}
	s := nicStatusText(v)
	for _, want := range []string{"固定", "已生效", "if4=5", "丢弃=3"} {
		if !contains(s, want) {
			t.Fatalf("status %q missing %q", s, want)
		}
	}
	v.NICStatus = 2
	if !contains(nicStatusText(v), "失败") {
		t.Fatalf("failed status not shown: %q", nicStatusText(v))
	}
}

func contains(s, sub string) bool {
	return len(sub) == 0 || (len(s) >= len(sub) && indexOf(s, sub) >= 0)
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}
