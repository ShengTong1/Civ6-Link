package netx

import (
	"errors"
	"net/netip"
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
	adapters := []SessionAdapter{
		mkAdapter("{A}", "以太网", true, 5, 5,
			v6a("2001:db8::5", 64, 0, false, true), // 临时地址
			v6a("2001:db8::6", 64, 0, false, false),
			v4a("192.168.1.10", 24)),
	}
	r, err := resolveNICFrom(adapters, NICSelection{Mode: NICModePinned, AdapterID: "{A}"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// 首选稳定 IPv6（非临时）。
	if r.IPv6.String() != "2001:db8::6" {
		t.Fatalf("expected stable IPv6, got %s", r.IPv6)
	}
	if r.IPv4.String() != "192.168.1.10" {
		t.Fatalf("expected IPv4 192.168.1.10, got %s", r.IPv4)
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
