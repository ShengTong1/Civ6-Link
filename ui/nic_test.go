package ui

import (
	"civlink/core/inject"
	"civlink/core/netx"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNICSelectionAutoUnchanged(t *testing.T) {
	// Auto selection must leave the inject config in auto mode.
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
	if s, err := loadNICSelection(path); err != nil || !s.IsAuto() {
		t.Fatalf("missing file must load auto, got %+v", s)
	}
	sel := nicSelection{Mode: "pinned", AdapterID: "{G}", IPv4: "10.0.0.5"}
	if err := saveNICSelection(path, sel); err != nil {
		t.Fatal(err)
	}
	got, err := loadNICSelection(path)
	if err != nil || got.Mode != "pinned" || got.AdapterID != "{G}" || got.IPv4 != "10.0.0.5" {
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

func TestNICSelectionCorruptCanBeReset(t *testing.T) {
	for _, contents := range []string{"{", "null", "[]", "{\"mode\":\"bad\"}", "{\"mode\":\"pinned\"}", "{\"mode\":\"pinned\",\"adapter_id\":\"{GUID}\",\"ipv4\":\"::1\"}"} {
		path := filepath.Join(t.TempDir(), "nic.json")
		if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := loadNICSelection(path); err == nil || !strings.Contains(err.Error(), "损坏") {
			t.Fatalf("accepted corrupt config %s: %v", contents, err)
		}
		if err := saveNICSelection(path, nicSelection{}); err != nil {
			t.Fatal(err)
		}
		if sel, err := loadNICSelection(path); err != nil || !sel.IsAuto() {
			t.Fatalf("reset failed: %+v %v", sel, err)
		}
	}
}

func TestNICOptionLabel(t *testing.T) {
	adapter := netx.SessionAdapter{Name: "以太网", Desc: "Intel I219"}
	if label := nicOptionLabel(adapter); label != "以太网（不可用）" {
		t.Fatalf("unexpected label: %q", label)
	}
}
