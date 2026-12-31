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

// DHCP on a low-priority (larger metric) adapter still beats SLAAC on the
// default-route adapter; explicit per-address picks are resolved afterwards.
func TestIPv6DHCPBeatsLinkAcrossAdapters(t *testing.T) {
	link := v6addr("2001:db8::1")
	link.PrefixOrig, link.SuffixOrig = netx.PrefixOriginRouterAdvertisement, netx.SuffixOriginLinkLayer
	link.ValidFor, link.PreferredFor = ^uint32(0), ^uint32(0)
	dhcp := v6addr("2001:db8::2")
	dhcp.PrefixOrig, dhcp.SuffixOrig = netx.PrefixOriginDhcp, netx.SuffixOriginDhcp
	dhcp.ValidFor, dhcp.PreferredFor = 86400, 86400
	adapters := []netx.SessionAdapter{
		v6Adapter("LINK", "以太网", 1, 12, link),
		v6Adapter("DHCP", "以太网 2", 50, 13, dhcp),
	}
	options, auto := ipv6AdapterChoices(adapters)
	if len(options) != 2 {
		t.Fatalf("expected 2 adapters, got %d", len(options))
	}
	if options[0].ID != "DHCP" || auto.ID != "DHCP" || auto.ip != dhcp.Addr {
		t.Fatalf("DHCP adapter must sort/pick first: %v auto=%v", options[0].ID, auto)
	}
	// Each adapter's own PrimaryAddr still prefers its DHCP/SLAAC address.
	got, ok := adapters[0].PrimaryAddr(6)
	if !ok || got != link.Addr {
		t.Fatalf("LINK adapter primary = %v, %v", got, ok)
	}
}

// Temporary (Random) global addresses must be shown with a lifetime hint, and
// a ULA address must not be chosen automatically over a temporary global one.
func TestIPv6TemporaryHintAndULA(t *testing.T) {
	random := v6addr("2408::1")
	random.Temporary = true
	random.SuffixOrig = netx.SuffixOriginRandom
	random.PrefixOrig = netx.PrefixOriginRouterAdvertisement
	random.ValidFor, random.PreferredFor = 3600, 3600
	ula := v6addr("fd00::1")
	ula.PrefixOrig, ula.SuffixOrig = netx.PrefixOriginRouterAdvertisement, netx.SuffixOriginLinkLayer
	ula.ValidFor, ula.PreferredFor = ^uint32(0), ^uint32(0)
	options, auto := ipv6AdapterChoices([]netx.SessionAdapter{
		v6Adapter("A", "A", 1, 12, ula, random),
	})
	if len(options) != 1 || auto.ID != "A" {
		t.Fatalf("unexpected options/auto: %+v", options)
	}
	if auto.ip == ula.Addr {
		t.Fatalf("ULA must not beat temporary global as default")
	}
	hint := auto.hint()
	if !strings.Contains(hint, "临时") || !strings.Contains(hint, "剩余寿命") {
		t.Fatalf("temporary hint missing: %q", hint)
	}
	// The ULA address stays explicitly selectable even though it is not the default.
	explicit := selectIPv6Address("A", "fd00::1")
	if explicit.IPv6 != "fd00::1" || explicit.AdapterID != "A" {
		t.Fatalf("explicit selection = %+v", explicit)
	}
	list := ipv6ExplicitAddresses(v6Adapter("A", "A", 1, 12, ula, random))
	if len(list) != 2 {
		t.Fatalf("explicit list = %+v", list)
	}
	if list[0].Addr != random.Addr {
		t.Fatalf("explicit list must put temporary before ULA, got %v", list[0].Addr)
	}
	if label := ipv6ExplicitLabel(list[1]); !strings.Contains(label, "唯一本地") {
		t.Fatalf("ULA label missing hint: %q", label)
	}
	if label := ipv6ExplicitLabel(list[0]); !strings.Contains(label, "临时") {
		t.Fatalf("temporary label missing hint: %q", label)
	}
}

// SkipAsSource and short-lifetime stable addresses are not offered as automatic
// picks, but remain explicitly selectable with a hint.
func TestIPv6UnstableAddressesExplicitOnly(t *testing.T) {
	skipped := v6addr("2408::1")
	skipped.PrefixOrig, skipped.SuffixOrig = netx.PrefixOriginDhcp, netx.SuffixOriginDhcp
	skipped.ValidFor, skipped.PreferredFor = ^uint32(0), ^uint32(0)
	skipped.SkipAsSource = true
	short := v6addr("2408::2")
	short.PrefixOrig, short.SuffixOrig = netx.PrefixOriginDhcp, netx.SuffixOriginDhcp
	short.ValidFor, short.PreferredFor = 1200, 1200
	good := v6addr("2408::3")
	good.PrefixOrig, good.SuffixOrig = netx.PrefixOriginDhcp, netx.SuffixOriginDhcp
	good.ValidFor, good.PreferredFor = 2*86400, 2*86400
	_, auto := ipv6AdapterChoices([]netx.SessionAdapter{v6Adapter("A", "A", 1, 12, skipped, short, good)})
	if auto.ip != good.Addr {
		t.Fatalf("auto should pick the healthy DHCP address, got %v", auto.ip)
	}
	if auto.hint() != "" {
		t.Fatalf("healthy address should have no hint, got %q", auto.hint())
	}
	// 只有 SkipAsSource 与短命地址时：自动不推荐（无可用 IPv6），显式选择仍可并带提示。
	_, auto = ipv6AdapterChoices([]netx.SessionAdapter{v6Adapter("A", "A", 1, 12, skipped, short)})
	if auto.ip.IsValid() {
		t.Fatalf("adapter with only degraded addresses must not be auto-recommended, got %v", auto.ip)
	}
}

// A short lifetime, SkipAsSource, or deprecated PreferredLifetime address is
// not the automatic pick when a healthy one exists on the same adapter.
func TestIPv6AutoSkipsDegraded(t *testing.T) {
	healthy := v6addr("2001:db8::10")
	healthy.PrefixOrig, healthy.SuffixOrig = netx.PrefixOriginRouterAdvertisement, netx.SuffixOriginLinkLayer
	healthy.ValidFor, healthy.PreferredFor = ^uint32(0), ^uint32(0)
	deprecated := v6addr("2001:db8::11")
	deprecated.PrefixOrig, deprecated.SuffixOrig = netx.PrefixOriginRouterAdvertisement, netx.SuffixOriginLinkLayer
	deprecated.ValidFor, deprecated.PreferredFor = 86400, 0
	skip := v6addr("2001:db8::12")
	skip.PrefixOrig, skip.SuffixOrig = netx.PrefixOriginDhcp, netx.SuffixOriginDhcp
	skip.ValidFor, skip.PreferredFor = 3*86400, 3*86400
	skip.SkipAsSource = true
	a := netx.SessionAdapter{ID: "A", Name: "A", Up: true, IfIndex6: 12, Metric6: 1,
		Addrs: []netx.SessionAddr{deprecated, skip, healthy}}
	_, auto := ipv6AdapterChoices([]netx.SessionAdapter{a})
	if auto.ip != healthy.Addr {
		t.Fatalf("auto = %v, want %v", auto.ip, healthy.Addr)
	}
}

// Explicit selection: a saved pinned selection with an IPv6 address resolves
// to exactly that address (including a Link source on a card that also has DHCP).
func TestIPv6ExplicitSelectionResolves(t *testing.T) {
	link := v6addr("2001:db8::1")
	link.PrefixOrig, link.SuffixOrig = netx.PrefixOriginRouterAdvertisement, netx.SuffixOriginLinkLayer
	dhcp := v6addr("2001:db8::2")
	dhcp.PrefixOrig, dhcp.SuffixOrig = netx.PrefixOriginDhcp, netx.SuffixOriginDhcp
	// Explicit choice is carried in the saved selection (adapter + address).
	sel := selectIPv6Address("A", "2001:db8::1")
	if sel.Mode != netx.NICModePinned || sel.AdapterID != "A" || sel.IPv6 != "2001:db8::1" || sel.IPv4 != "" {
		t.Fatalf("explicit selection = %+v", sel)
	}
	// The adapter's own automatic pick for the same card is DHCP.
	a := netx.SessionAdapter{ID: "A", Name: "A", Up: true, IfIndex6: 12, Metric6: 1,
		Addrs: []netx.SessionAddr{link, dhcp}}
	if got, ok := a.PrimaryAddr(6); !ok || got != dhcp.Addr {
		t.Fatalf("automatic pick = %v, %v; want %v", got, ok, dhcp.Addr)
	}
	// Explicit addresses list every global address with the recommended order first.
	list := ipv6ExplicitAddresses(a)
	if len(list) != 2 || list[0].Addr != dhcp.Addr || list[1].Addr != link.Addr {
		t.Fatalf("explicit list = %+v", list)
	}
	if got := ipv6ExplicitLabel(list[1]); got != "2001:db8::1" {
		t.Fatalf("stable explicit label = %q", got)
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
