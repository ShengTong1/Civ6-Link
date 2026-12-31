package netx

import (
	"errors"
	"net/netip"
	"strings"
	"testing"
)

func mkAdapter(id, name string, up bool, if4, if6 uint32, addrs ...SessionAddr) SessionAdapter {
	return SessionAdapter{
		ID: id, Name: name, Up: up, IfIndex4: if4, IfIndex6: if6,
		Addrs: addrs,
	}
}

func v4a(s string, plen int) SessionAddr {
	return SessionAddr{Addr: netip.MustParseAddr(s), PrefixLen: plen, DADOK: true}
}

func v6a(s string, plen int, scope uint32, linkLocal, temp bool) SessionAddr {
	return SessionAddr{Addr: netip.MustParseAddr(s), PrefixLen: plen, ScopeID: scope, LinkLocal: linkLocal, Temporary: temp, DADOK: true}
}

// TestResolveNICRejectsStaleAddress：显式地址不在所选卡上时必须报错，绝不回退到其它地址。
func TestResolveNICRejectsStaleAddress(t *testing.T) {
	adapters := []SessionAdapter{
		mkAdapter("{A}", "以太网", true, 5, 5, v4a("192.168.1.10", 24), v6a("fe80::10", 64, 5, true, false)),
	}
	// 该地址属于另一张卡/已变化，必须拒绝。
	_, err := resolveNICFrom(adapters, NICSelection{Mode: NICModePinned, AdapterID: "{A}", IPv4: "192.168.1.99"})
	if !errors.Is(err, ErrNICStaleAddr) {
		t.Fatalf("expected ErrNICStaleAddr, got %v", err)
	}
	// 地址族不符也必须拒绝。
	_, err = resolveNICFrom(adapters, NICSelection{Mode: NICModePinned, AdapterID: "{A}", IPv4: "fe80::10"})
	if !errors.Is(err, ErrNICStaleAddr) {
		t.Fatalf("expected ErrNICStaleAddr for family mismatch, got %v", err)
	}
	// 合法地址应成功。
	r, err := resolveNICFrom(adapters, NICSelection{Mode: NICModePinned, AdapterID: "{A}", IPv4: "192.168.1.10"})
	if err != nil || r == nil || r.IPv4.String() != "192.168.1.10" {
		t.Fatalf("expected success with 192.168.1.10, got %+v err=%v", r, err)
	}
}

// TestResolveNICKeepsExplicitVPN：显式选择的 VPN/虚拟卡不能被启发式规则排除。
func TestResolveNICKeepsExplicitVPN(t *testing.T) {
	adapters := []SessionAdapter{
		mkAdapter("{TS}", "Tailscale", true, 12, 12, v4a("100.101.102.103", 32)),
		mkAdapter("{ETH}", "以太网", true, 5, 5, v4a("192.168.1.10", 24)),
	}
	adapters[0].Virtual = true
	adapters[0].VirtualName = "Tailscale"
	r, err := resolveNICFrom(adapters, NICSelection{Mode: NICModePinned, AdapterID: "{TS}"})
	if err != nil {
		t.Fatalf("explicit VPN selection must resolve, got %v", err)
	}
	if !r.HasIPv4() || r.IPv4.String() != "100.101.102.103" {
		t.Fatalf("expected Tailscale address, got %+v", r)
	}
	if !r.Adapter.Virtual {
		t.Fatalf("adapter should retain Virtual flag")
	}
}

// TestSourceIPv6ZoneResolvedLocally：链路本地 IPv6 的 scope 必须由本机 ifIndex 补齐，
// 对端传来的数字 ifIndex 不能直接沿用；不匹配的 zone 应被拒绝。
func TestSourceIPv6ZoneResolvedLocally(t *testing.T) {
	adapters := []SessionAdapter{
		mkAdapter("{A}", "以太网", true, 5, 7, v6a("fe80::abcd", 64, 7, true, false)),
	}
	// 不带 zone：scope 应补为本机 ifIndex6=7。
	r, err := resolveNICFrom(adapters, NICSelection{Mode: NICModePinned, AdapterID: "{A}", IPv6: "fe80::abcd"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if r.ScopeID != 7 {
		t.Fatalf("expected scope 7, got %d", r.ScopeID)
	}
	// 带本机 ifIndex 的 zone：接受。
	if _, err := resolveNICFrom(adapters, NICSelection{Mode: NICModePinned, AdapterID: "{A}", IPv6: "fe80::abcd%7"}); err != nil {
		t.Fatalf("zone %%7 should be accepted: %v", err)
	}
	// 带网卡名的 zone：接受。
	if _, err := resolveNICFrom(adapters, NICSelection{Mode: NICModePinned, AdapterID: "{A}", IPv6: "fe80::abcd%以太网"}); err != nil {
		t.Fatalf("zone by name should be accepted: %v", err)
	}
	// 带对端错误 ifIndex 的 zone：拒绝（不能沿用对端数字）。
	_, err = resolveNICFrom(adapters, NICSelection{Mode: NICModePinned, AdapterID: "{A}", IPv6: "fe80::abcd%99"})
	if !errors.Is(err, ErrNICStaleAddr) {
		t.Fatalf("expected ErrNICStaleAddr for foreign zone, got %v", err)
	}
}

func TestResolveNICAutoReturnsNil(t *testing.T) {
	for _, sel := range []NICSelection{{}, {Mode: NICModeAuto}, {Mode: NICModeAuto, AdapterID: "{X}"}} {
		r, err := resolveNICFrom(nil, sel)
		if err != nil || r != nil {
			t.Fatalf("auto must return nil,nil; got %+v,%v", r, err)
		}
	}
}

func TestResolveNICNotFound(t *testing.T) {
	adapters := []SessionAdapter{mkAdapter("{A}", "以太网", true, 5, 5, v4a("192.168.1.10", 24))}
	_, err := resolveNICFrom(adapters, NICSelection{Mode: NICModePinned, AdapterID: "{MISSING}"})
	if !errors.Is(err, ErrNICNotFound) {
		t.Fatalf("expected ErrNICNotFound, got %v", err)
	}
}

func TestResolveNICDown(t *testing.T) {
	adapters := []SessionAdapter{mkAdapter("{A}", "以太网", false, 5, 5, v4a("192.168.1.10", 24))}
	_, err := resolveNICFrom(adapters, NICSelection{Mode: NICModePinned, AdapterID: "{A}"})
	if !errors.Is(err, ErrNICDown) {
		t.Fatalf("expected ErrNICDown, got %v", err)
	}
}

func TestResolveNICAutoPicksPrimary(t *testing.T) {
	// 临时地址即使数值更小也不能压过稳定地址。
	temporary := v6a("2001:db8::5", 64, 0, false, true)
	temporary.PrefixOrig = PrefixOriginRouterAdvertisement
	adapters := []SessionAdapter{
		mkAdapter("{A}", "以太网", true, 5, 5,
			temporary, // 临时地址
			v6a("2001:db8::6", 64, 0, false, false), // 无来源信息（视为普通稳定地址）
			v4a("192.168.1.10", 24)),
	}
	r, err := resolveNICFrom(adapters, NICSelection{Mode: NICModePinned, AdapterID: "{A}"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// 没有 DHCP/静态时，稳定地址优先于临时地址。
	if r.IPv6.String() != "2001:db8::6" {
		t.Fatalf("expected stable IPv6, got %s", r.IPv6)
	}
	if r.IPv4.String() != "192.168.1.10" {
		t.Fatalf("expected IPv4 192.168.1.10, got %s", r.IPv4)
	}
}

// TestIPv6AutoDHCPBeatsLinkSameAdapter：同卡 Link(SLAAC) 2001:db8::1 与 DHCP 2001:db8::2，
// 即使 Link 数值更小也必须选 DHCP；显式选择 Link 仍允许。
func TestIPv6AutoDHCPBeatsLinkSameAdapter(t *testing.T) {
	link := v6a("2001:db8::1", 64, 0, false, false)
	link.PrefixOrig, link.SuffixOrig = PrefixOriginRouterAdvertisement, SuffixOriginLinkLayer
	link.ValidFor, link.PreferredFor = ^uint32(0), ^uint32(0)
	dhcp := v6a("2001:db8::2", 128, 0, false, false)
	dhcp.PrefixOrig, dhcp.SuffixOrig = PrefixOriginDhcp, SuffixOriginDhcp
	dhcp.ValidFor, dhcp.PreferredFor = 86400, 86400
	adapters := []SessionAdapter{mkAdapter("{A}", "以太网", true, 5, 5, link, dhcp)}
	for i := 0; i < 2; i++ {
		r, err := resolveNICFrom(adapters, NICSelection{Mode: NICModePinned, AdapterID: "{A}"})
		if err != nil || r.IPv6.String() != "2001:db8::2" {
			t.Fatalf("auto must pick DHCP v6, got %v %v", r, err)
		}
		if r.IPv6Hint() != "" {
			t.Fatalf("unexpected hint for preferred DHCP: %q", r.IPv6Hint())
		}
		adapters[0].Addrs = []SessionAddr{dhcp, link}
	}
	// 显式选择 Link 来源地址允许（回落到稳定 SLAAC）。
	r, err := resolveNICFrom(adapters, NICSelection{Mode: NICModePinned, AdapterID: "{A}", IPv6: "2001:db8::1"})
	if err != nil || r.IPv6.String() != "2001:db8::1" {
		t.Fatalf("explicit Link address must be selectable, got %v %v", r, err)
	}
}

// TestIPv6AutoPrefersManualStatic：明确静态（Manual）高于 DHCP 之外的稳定 SLAAC。
func TestIPv6AutoPrefersManualStatic(t *testing.T) {
	slaac := v6a("2001:db8::1", 64, 0, false, false)
	slaac.PrefixOrig, slaac.SuffixOrig = PrefixOriginRouterAdvertisement, SuffixOriginLinkLayer
	static := v6a("2001:db8::9", 64, 0, false, false)
	static.PrefixOrig, static.SuffixOrig = PrefixOriginManual, SuffixOriginManual
	static.ValidFor, static.PreferredFor = ^uint32(0), ^uint32(0)
	r, err := resolveNICFrom([]SessionAdapter{mkAdapter("{A}", "以太网", true, 5, 5, slaac, static)},
		NICSelection{Mode: NICModePinned, AdapterID: "{A}"})
	if err != nil || r.IPv6.String() != "2001:db8::9" {
		t.Fatalf("manual static must beat SLAAC, got %v %v", r, err)
	}
}

// TestIPv6SkipAsSourceExcluded：SkipAsSource 的 DHCP/静态地址不参与自动推荐，
// 自动回落到稳定 SLAAC；显式选择仍然允许。
func TestIPv6SkipAsSourceExcluded(t *testing.T) {
	skipped := v6a("2001:db8::1", 64, 0, false, false)
	skipped.PrefixOrig, skipped.SuffixOrig = PrefixOriginDhcp, SuffixOriginDhcp
	skipped.ValidFor, skipped.PreferredFor = ^uint32(0), ^uint32(0)
	skipped.SkipAsSource = true
	slaac := v6a("2001:db8::2", 64, 0, false, false)
	slaac.PrefixOrig, slaac.SuffixOrig = PrefixOriginRouterAdvertisement, SuffixOriginLinkLayer
	slaac.ValidFor, slaac.PreferredFor = ^uint32(0), ^uint32(0)
	adapters := []SessionAdapter{mkAdapter("{A}", "以太网", true, 5, 5, skipped, slaac)}
	r, err := resolveNICFrom(adapters, NICSelection{Mode: NICModePinned, AdapterID: "{A}"})
	if err != nil || r.IPv6.String() != "2001:db8::2" {
		t.Fatalf("SkipAsSource address must not be auto-picked, got %v %v", r, err)
	}
	// 只有 SkipAsSource 地址时：自动不推荐（无可用），显式选择仍指出提示。
	only := []SessionAdapter{mkAdapter("{A}", "以太网", true, 5, 5, skipped)}
	r, err = resolveNICFrom(only, NICSelection{Mode: NICModePinned, AdapterID: "{A}", IPv6: "2001:db8::1"})
	if err != nil || r.IPv6.String() != "2001:db8::1" {
		t.Fatalf("explicit SkipAsSource address must be selectable, got %v %v", r, err)
	}
	if !strings.Contains(r.IPv6Hint(), "SkipAsSource") {
		t.Fatalf("explicit SkipAsSource selection should carry a hint, got %q", r.IPv6Hint())
	}
}

// TestIPv6LifetimeExcluded：剩余有效寿命不足的 Preferred 地址（如即将续租/过期的
// DHCP 或弃用中的地址）不作为自动推荐，寿命偏短但可用时给出提示。
func TestIPv6LifetimeExcluded(t *testing.T) {
	short := v6a("2001:db8::1", 128, 0, false, false)
	short.PrefixOrig, short.SuffixOrig = PrefixOriginDhcp, SuffixOriginDhcp
	short.ValidFor, short.PreferredFor = 1800, 1800
	good := v6a("2001:db8::2", 128, 0, false, false)
	good.PrefixOrig, good.SuffixOrig = PrefixOriginDhcp, SuffixOriginDhcp
	good.ValidFor, good.PreferredFor = 3*86400, 3*86400
	r, err := resolveNICFrom([]SessionAdapter{mkAdapter("{A}", "以太网", true, 5, 5, short, good)},
		NICSelection{Mode: NICModePinned, AdapterID: "{A}"})
	if err != nil || r.IPv6.String() != "2001:db8::2" {
		t.Fatalf("short-lifetime address must not be auto-picked, got %v %v", r, err)
	}
	// 只有短命地址时显式可选，并带寿命提示。
	r, err = resolveNICFrom([]SessionAdapter{mkAdapter("{A}", "以太网", true, 5, 5, short)},
		NICSelection{Mode: NICModePinned, AdapterID: "{A}", IPv6: "2001:db8::1"})
	if err != nil || r.IPv6.String() != "2001:db8::1" {
		t.Fatalf("explicit short-lifetime address must be selectable, got %v %v", r, err)
	}
	if !strings.Contains(r.IPv6Hint(), "剩余寿命") {
		t.Fatalf("short lifetime should be hinted, got %q", r.IPv6Hint())
	}
	// PreferredLifetime 用尽（弃用：仅 Valid 尚存）不参与自动推荐。
	// DAD 状态仍为 Preferred 时（测试夹具）由生命周期兜底；Windows 上弃用地址
	// 的 DadState 为 Deprecated，DADOK 已为 false。
	deprecated := v6a("2001:db8::3", 64, 0, false, false)
	deprecated.PrefixOrig, deprecated.SuffixOrig = PrefixOriginRouterAdvertisement, SuffixOriginLinkLayer
	deprecated.ValidFor, deprecated.PreferredFor = 7*86400, 0
	if got, ok := (&SessionAdapter{Addrs: []SessionAddr{deprecated}}).PrimaryAddr(6); ok {
		t.Fatalf("deprecated address (no preferred lifetime) must not be auto-picked, got %v", got)
	}
	// 弃用地址若 DADState=Deprecated（3），DADOK=false，不参与任何选择。
	deprecated.DADOK = false
	deprecated.DADState = 3
	if got, ok := (&SessionAdapter{Addrs: []SessionAddr{deprecated}}).PrimaryAddr(6); ok {
		t.Fatalf("deprecated address must not be picked, got %v", got)
	}
}

// TestIPv6TemporaryAndULAHints：只有 Random 全球地址或另有稳定 ULA 时，
// 自动仍兜底展示 Random；提示其为临时地址；稳定全球地址存在时不选 ULA/临时。
func TestIPv6TemporaryAndULAHints(t *testing.T) {
	random := v6a("2001:db8::1", 64, 0, false, true)
	random.PrefixOrig, random.SuffixOrig = PrefixOriginRouterAdvertisement, SuffixOriginRandom
	random.ValidFor, random.PreferredFor = 3600, 3600
	ula := v6a("fd00::1", 64, 0, false, false)
	ula.PrefixOrig, ula.SuffixOrig = PrefixOriginRouterAdvertisement, SuffixOriginLinkLayer
	ula.ValidFor, ula.PreferredFor = ^uint32(0), ^uint32(0)
	r, err := resolveNICFrom([]SessionAdapter{mkAdapter("{A}", "以太网", true, 5, 5, random)},
		NICSelection{Mode: NICModePinned, AdapterID: "{A}"})
	if err != nil || r.IPv6.String() != "2001:db8::1" {
		t.Fatalf("temporary-only adapter should still fall back to Random, got %v %v", r, err)
	}
	if !strings.Contains(r.IPv6Hint(), "临时") || !strings.Contains(r.IPv6Hint(), "剩余寿命") {
		t.Fatalf("temporary hint missing: %q", r.IPv6Hint())
	}
	// 稳定 ULA 存在但无稳定全球地址：自动仍展示 Random（只连同一虚拟局域网时 ULA 可显式选）。
	r, err = resolveNICFrom([]SessionAdapter{mkAdapter("{A}", "以太网", true, 5, 5, ula, random)},
		NICSelection{Mode: NICModePinned, AdapterID: "{A}"})
	if err != nil || r.IPv6.String() != "2001:db8::1" {
		t.Fatalf("Random global should be default over ULA, got %v %v", r, err)
	}
	r, err = resolveNICFrom([]SessionAdapter{mkAdapter("{A}", "以太网", true, 5, 5, ula, random)},
		NICSelection{Mode: NICModePinned, AdapterID: "{A}", IPv6: "fd00::1"})
	if err != nil || r.IPv6.String() != "fd00::1" {
		t.Fatalf("ULA explicit selection must be allowed, got %v %v", r, err)
	}
	if !strings.Contains(r.IPv6Hint(), "唯一本地") {
		t.Fatalf("ULA hint missing: %q", r.IPv6Hint())
	}
	// 有稳定 SLAAC 时，Random 不再被默认展示。
	slaac := v6a("2001:db8::2", 64, 0, false, false)
	slaac.PrefixOrig, slaac.SuffixOrig = PrefixOriginRouterAdvertisement, SuffixOriginLinkLayer
	slaac.ValidFor, slaac.PreferredFor = ^uint32(0), ^uint32(0)
	r, err = resolveNICFrom([]SessionAdapter{mkAdapter("{A}", "以太网", true, 5, 5, random, ula, slaac)},
		NICSelection{Mode: NICModePinned, AdapterID: "{A}"})
	if err != nil || r.IPv6.String() != "2001:db8::2" {
		t.Fatalf("stable global should hide Random/ULA, got %v %v", r, err)
	}
}

func TestResolveNICRejectsDeprecatedAddr(t *testing.T) {
	dep := SessionAddr{Addr: netip.MustParseAddr("192.168.1.10"), PrefixLen: 24, DADOK: false, DADState: 2}
	adapters := []SessionAdapter{mkAdapter("{A}", "以太网", true, 5, 5, dep)}
	_, err := resolveNICFrom(adapters, NICSelection{Mode: NICModePinned, AdapterID: "{A}", IPv4: "192.168.1.10"})
	if !errors.Is(err, ErrNICStaleAddr) {
		t.Fatalf("expected ErrNICStaleAddr for deprecated addr, got %v", err)
	}
}

func TestIPv4IfIndexNetworkOrder(t *testing.T) {
	r := &ResolvedNIC{IfIndex4: 0x01020304}
	// 0x01020304 网络字节序 = 0x04030201
	if got := r.IPv4IfIndexNetworkOrder(); got != 0x04030201 {
		t.Fatalf("network order = %#x, want 0x04030201", got)
	}
}

// TestIPv6ExplicitRejectsWrongAdapter：显式地址必须属于所选网卡且严格报错；
// 显式选择临时/ULA 地址仍允许并带提示。
func TestIPv6ExplicitRejectsWrongAdapter(t *testing.T) {
	link := SessionAddr{Addr: netip.MustParseAddr("2001:db8::1"), PrefixLen: 64, DADOK: true,
		PrefixOrig: PrefixOriginRouterAdvertisement, SuffixOrig: SuffixOriginLinkLayer, ValidFor: ^uint32(0), PreferredFor: ^uint32(0)}
	dhcp := SessionAddr{Addr: netip.MustParseAddr("2001:db8::2"), PrefixLen: 128, DADOK: true,
		PrefixOrig: PrefixOriginDhcp, SuffixOrig: SuffixOriginDhcp, ValidFor: 86400, PreferredFor: 86400}
	adapters := []SessionAdapter{
		mkAdapter("{A}", "以太网", true, 5, 5, link),
		mkAdapter("{B}", "WLAN", true, 6, 6, dhcp),
	}
	_, err := resolveNICFrom(adapters, NICSelection{Mode: NICModePinned, AdapterID: "{A}", IPv6: "2001:db8::2"})
	if !errors.Is(err, ErrNICStaleAddr) || !strings.Contains(err.Error(), "2001:db8::2") {
		t.Fatalf("explicit address on another adapter must be rejected: %v", err)
	}
	ula := SessionAddr{Addr: netip.MustParseAddr("fd12::1"), PrefixLen: 64, DADOK: true,
		PrefixOrig: PrefixOriginRouterAdvertisement, SuffixOrig: SuffixOriginLinkLayer, ValidFor: ^uint32(0), PreferredFor: ^uint32(0)}
	adapters[0].Addrs = append(adapters[0].Addrs, ula)
	r, err := resolveNICFrom(adapters, NICSelection{Mode: NICModePinned, AdapterID: "{A}", IPv6: "fd12::1"})
	if err != nil {
		t.Fatalf("explicit ULA must resolve: %v", err)
	}
	if r.IPv6.String() != "fd12::1" || !strings.Contains(r.IPv6Hint(), "唯一本地") {
		t.Fatalf("ULA explicit result = %v hint=%q", r.IPv6, r.IPv6Hint())
	}
}
