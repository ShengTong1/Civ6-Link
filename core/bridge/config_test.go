package bridge

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestGuestBridgePortIsolationRules(t *testing.T) {
	valid := [][2]uint16{{46300, 46301}, {46310, 46320}, {10000, 11000}}
	for _, p := range valid {
		if err := ValidateGuestBridgePorts(p[0], p[1]); err != nil {
			t.Fatalf("expected valid %v: %v", p, err)
		}
	}
	invalid := [][2]uint16{
		{62056, 46301}, // game session port
		{62057, 46301}, // legacy conflict port
		{62900, 46301}, // discovery range start
		{62999, 46301}, // discovery range end
		{46300, 62056}, // disc base = game port
		{46300, 62900}, // disc base = discovery port
		{46300, 62897}, // disc range 62897..62900 touches 62900
		{46303, 46301}, // data port inside disc range 46301..46304
		{46300, 46300}, // data port == disc base
		{0, 46301},     // zero port
		{46300, 65534}, // disc range overflows 65535
	}
	for _, p := range invalid {
		if err := ValidateGuestBridgePorts(p[0], p[1]); err == nil {
			t.Fatalf("expected invalid ports rejected: %v", p)
		}
	}
	dp, bp, err := ProbeGuestPorts(0, 0)
	if err != nil {
		t.Fatalf("ProbeGuestPorts failed: %v", err)
	}
	if err := ValidateGuestBridgePorts(dp, bp); err != nil {
		t.Fatalf("probed ports invalid: %d %d: %v", dp, bp, err)
	}
}

func TestBridgeDLLPresetsAndJSONSchema(t *testing.T) {
	g := GuestBridgeDLLConfig(0)
	if g.EnableP2P || g.HostAddress != "127.0.0.1" || g.HostPort != 46300 || g.Role != RoleClient || g.MtuClamp1200 ||
		g.BridgeDiscoveryBase != 46301 {
		t.Fatalf("guest preset mismatch: %+v", g)
	}
	if err := g.Validate(); err != nil {
		t.Fatal(err)
	}
	js, _ := json.Marshal(g)
	for _, key := range []string{`"host_address":"127.0.0.1"`, `"host_port":46300`, `"enable_p2p":false`, `"discovery_port_base":62900`, `"bridge_discovery_base":46301`} {
		if !strings.Contains(string(js), key) {
			t.Fatalf("guest JSON missing %s: %s", key, js)
		}
	}

	h := HostBridgeDLLConfig()
	if h.Role != RoleHost || h.EnableP2P || h.HostPort != 62056 || h.HostAddress != "" || h.BridgeDiscoveryBase != 0 {
		t.Fatalf("host preset mismatch: %+v", h)
	}
	if err := h.Validate(); err != nil {
		t.Fatal(err)
	}
	js, _ = json.Marshal(h)
	if strings.Contains(string(js), "bridge_discovery_base") {
		t.Fatalf("host JSON should omit the guest discovery field: %s", js)
	}

	for _, hostIP := range []string{"", CL2HubIP} {
		v := VLANBroadcastOverlayDLLConfig(hostIP)
		if v.Mode != "vlan_broadcast" || v.EnableP2P || v.HostAddress != hostIP || v.BridgeDiscoveryBase != 0 {
			t.Fatalf("vlan overlay preset mismatch: %+v", v)
		}
		if err := v.Validate(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDLLBridgeDiscoveryValidation(t *testing.T) {
	g := GuestBridgeDLLConfigForPorts(46310, 46320)
	if err := g.Validate(); err != nil || g.HostPort != 46310 || g.BridgeDiscoveryBase != 46320 {
		t.Fatalf("custom guest preset: %+v, %v", g, err)
	}
	for _, base := range []uint16{46308, 62056, 62897, 65533} {
		g.BridgeDiscoveryBase = base
		if err := g.Validate(); err == nil {
			t.Errorf("accepted invalid bridge discovery base %d", base)
		}
	}
	h := HostBridgeDLLConfig()
	h.BridgeDiscoveryBase = DefaultClientDiscPortBase
	if err := h.Validate(); err == nil {
		t.Error("accepted bridge discovery base on host")
	}
}

func TestBridgeConfigSafetyDefaults(t *testing.T) {
	if CloudRelayPort != 34800 || CloudCL2Port != 34837 || CloudRelayPort == CloudCL2Port {
		t.Fatal("port separation constants wrong")
	}
	if CloudRelayPresetAddr != "43.155.178.217:34800" {
		t.Fatal("cloud relay preset constant wrong")
	}
	// Zero implicit cloud dialing: BridgeConfig has no default RelayAddr.
	c := DefaultBridgeConfig(RoleClient)
	if c.RelayAddr != "" {
		t.Fatal("DefaultBridgeConfig must not preset an implicit RelayAddr")
	}
	if _, err := NewBridge(c); err == nil {
		t.Fatal("NewBridge must require explicit RelayAddr")
	}
	// Non-loopback DataBind rejected (Bridge local side only faces loopback DLL).
	c.RelayAddr = "127.0.0.1:34800"
	c.Room = 1
	c.DataBind = "192.168.1.10"
	if _, err := NewBridge(c); err == nil {
		t.Fatal("non-loopback DataBind accepted")
	}
	// Reserved guest data port rejected before binding sockets.
	c.DataBind = "127.0.0.1"
	c.DataPort = 62900
	if _, err := NewBridge(c); err == nil {
		t.Fatal("reserved guest port 62900 accepted")
	}
}
