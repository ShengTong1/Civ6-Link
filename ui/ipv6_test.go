package ui

import (
	"civlink/core/netx"
	"net/netip"
	"strings"
	"testing"
)

func v6Adapter(id, name string, metric6, index6 uint32, addrs ...netx.SessionAddr) netx.SessionAdapter {
	return netx.SessionAdapter{
		ID: id, Name: name, Up: true, Metric6: metric6, IfIndex6: index6, Addrs: addrs,
	}
}

func v6addr(s string) netx.SessionAddr {
	return netx.SessionAddr{Addr: netip.MustParseAddr(s), PrefixLen: 64, DADOK: true}
}

func v4addr(s string) netx.SessionAddr {
	return netx.SessionAddr{Addr: netip.MustParseAddr(s), PrefixLen: 24, DADOK: true}
}

func TestIPv6AdapterChoicesSortAndAuto(t *testing.T) {
	options, auto := ipv6AdapterChoices([]netx.SessionAdapter{
		v6Adapter("WLAN", "WLAN", 30, 13, v6addr("2408:822e::1"), v4addr("192.168.1.5")),
		v6Adapter("ETH", "以太网", 10, 25, v6addr("2408:822e::2")),
		v6Adapter("LL", "仅链路本地", 5, 40, v6addr("fe80::1")),
		{ID: "断开", Name: "断开", Up: false, IfIndex6: 50, Addrs: []netx.SessionAddr{v6addr("2408:822e::3")}},
		v6Adapter("V4ONLY", "仅IPv4", 1, 60, v4addr("192.168.1.9")),
	})
	// Link-local-only adapters are not eligible (they cannot carry a public
	// IPv6 direct session), leaving the dual-stack and IPv6-only adapters.
	if len(options) != 2 {
		t.Fatalf("expected 2 IPv6-capable adapters, got %d: %+v", len(options), options)
	}
	// Metric6 ascending: ETH(10) < WLAN(30).
	if options[0].Name != "以太网" || options[1].Name != "WLAN" {
		t.Fatalf("unexpected sort order: %v %v", options[0].Name, options[1].Name)
	}
	// Auto must skip the link-local-only adapter and pick the best global IPv6.
	if auto.Name != "以太网" || auto.ip.String() != "2408:822e::2" {
		t.Fatalf("auto picked %q %s, want 以太网 2408:822e::2", auto.Name, auto.ip)
	}
}

func TestIPv6StableBeforeTemporary(t *testing.T) {
	privacy := v6addr("2408::1")
	privacy.Temporary = true
	stable := v6addr("2408::2")
	stable.SuffixOrig = 3 // IpSuffixOriginDhcp
	_, auto := ipv6AdapterChoices([]netx.SessionAdapter{
		v6Adapter("A", "A", 1, 12, privacy),
		v6Adapter("B", "B", 20, 13, v6addr("fe80::1"), v6addr("fd00::1"), privacy, stable),
	})
	if auto.ID != "B" || auto.ip != stable.Addr {
		t.Fatal(auto)
	}
}

func TestIPv6AdapterChoicesEmpty(t *testing.T) {
	options, auto := ipv6AdapterChoices([]netx.SessionAdapter{
		v6Adapter("V4ONLY", "仅IPv4", 1, 60, v4addr("192.168.1.9")),
	})
	if len(options) != 0 || auto.ip.IsValid() {
		t.Fatalf("IPv4-only adapter must not be eligible: %+v %v", options, auto)
	}
}

func TestParseIPv6HostInput(t *testing.T) {
	good := map[string]string{
		"2001:db8::1":         "2001:db8::1",
		"[2001:db8::1]":       "2001:db8::1",
		"[2001:db8::1]:62056": "2001:db8::1",
		"  2001:db8::1  ":     "2001:db8::1",
		"2408:822e:4b0::91c":  "2408:822e:4b0::91c",
	}
	for input, want := range good {
		in, err := parseIPv6HostInput(input)
		if err != nil || in.Host != want || !in.IsIPv6() {
			t.Fatalf("input %q -> %+v, %v (want host %q)", input, in, err, want)
		}
	}
	bad := map[string]string{
		"192.168.1.10":       "IPv4",
		"192.168.1.10:62056": "IPv4",
		"example.com":        "域名",
		"":                   "填写",
	}
	for input, want := range bad {
		if _, err := parseIPv6HostInput(input); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("input %q: expected error containing %q, got %v", input, want, err)
		}
	}
}

func TestValidateIPv6GuestRejectsIPv4Target(t *testing.T) {
	// Auto NIC (nil resolved) with an IPv4 target must be rejected before start.
	_, _, err := validateIPv6Guest(nicSelection{}, "192.168.1.10")
	if err == nil || !strings.Contains(err.Error(), "IPv4") {
		t.Fatalf("IPv4 target must be rejected, got %v", err)
	}
	// A valid IPv6 target with auto NIC passes.
	in, resolved, err := validateIPv6Guest(nicSelection{}, "2001:db8::1")
	if err != nil || resolved != nil || in.Host != "2001:db8::1" {
		t.Fatalf("valid IPv6 target with auto NIC should pass: %+v %v %v", in, resolved, err)
	}
}

func TestValidateIPv6GuestPureIPv6NICError(t *testing.T) {
	// A pinned adapter that resolves but has no IPv6 must produce a clear error.
	// Use a nonexistent adapter to force a resolve error path with a message.
	_, _, err := validateIPv6Guest(nicSelection{Mode: "pinned", AdapterID: "{MISSING}"}, "2001:db8::1")
	if err == nil {
		t.Fatal("missing pinned adapter must error")
	}
	if !strings.Contains(err.Error(), "网卡") {
		t.Fatalf("error should mention the adapter: %v", err)
	}
}

func TestBuildIPv6DirectConfig(t *testing.T) {
	// Host: mode=ipv6, role=host, no host address.
	cfg, err := buildIPv6DirectConfig(true, "", 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Mode != "ipv6" || cfg.Role != "host" || cfg.HostAddress != "" {
		t.Fatalf("host config wrong: %+v", cfg)
	}
	// Guest: mode=ipv6, role=client, host address + port.
	cfg, err = buildIPv6DirectConfig(false, "2001:db8::1", 62056, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Mode != "ipv6" || cfg.Role != "client" || cfg.HostAddress != "2001:db8::1" || cfg.HostPort != 62056 {
		t.Fatalf("guest config wrong: %+v", cfg)
	}
	// Guest with no address is rejected.
	if _, err := buildIPv6DirectConfig(false, "", 0, nil); err == nil {
		t.Fatal("guest without address must fail")
	}
	// Pinned dual-stack adapter flows into the NIC policy.
	resolved := &netx.ResolvedNIC{
		Mode: "pinned", AdapterID: "{G}",
		IPv4: netip.MustParseAddr("192.168.1.10"), IPv6: netip.MustParseAddr("2408:822e::1"),
	}
	cfg, err = buildIPv6DirectConfig(true, "", 0, resolved)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.NICPolicy != "pinned" || cfg.NICAdapterID != "{G}" || cfg.NICIPv4 != "" || cfg.NICIPv6 != "2408:822e::1" {
		t.Fatalf("pinned NIC not applied: %+v", cfg)
	}
	// The config must validate (mode ipv6 is accepted by the hook parser).
	if err := cfg.Validate(); err != nil {
		t.Fatalf("ipv6 direct config must validate: %v", err)
	}
}

func TestFormatIPv6Endpoint(t *testing.T) {
	ap := netip.MustParseAddr("2001:db8::1")
	if got := formatIPv6Endpoint(ap, 62056); got != "[2001:db8::1]:62056" {
		t.Fatalf("endpoint = %q", got)
	}
	if got := formatIPv6Endpoint(ap, 0); got != "[2001:db8::1]:62056" {
		t.Fatalf("default port endpoint = %q", got)
	}
}

func TestIPv6ErrorText(t *testing.T) {
	if got := ipv6ErrorText(nil); got != "" {
		t.Fatalf("nil error text = %q", got)
	}
	if got := ipv6ErrorText(errString("所选网卡没有可用的 IPv6 地址")); !strings.Contains(got, "IPv6") {
		t.Fatalf("nic ipv6 error text = %q", got)
	}
	if got := ipv6ErrorText(errString("fe80 link local")); !strings.Contains(got, "链路本地") {
		t.Fatalf("link-local error text = %q", got)
	}
}

type errString string

func (e errString) Error() string { return string(e) }
