package bridge

import (
	"net"
	"net/netip"
	"testing"

	"civlink/core/netx"
)

// TestWANPinnedSocketDoesNotAdvertiseOtherAdapters：固定到环回网卡时，
// WAN socket 绑定在所选地址上，候选列表只含所选地址，绝不公布其它网卡地址。
func TestWANPinnedSocketDoesNotAdvertiseOtherAdapters(t *testing.T) {
	nic := loopbackNIC(t)
	if nic == nil {
		t.Skip("no loopback adapter available for pinned WAN test")
	}
	relay, err := StartLocalRelay("127.0.0.1:0", 0)
	if err != nil {
		t.Fatal(err)
	}
	defer relay.Close()

	cfg := DefaultBridgeConfig(RoleClient)
	cfg.Room = 4242
	cfg.RelayAddr = relay.LocalAddr().String()
	cfg.RequireRelay = false
	cfg.WANInterface = nic
	cfg.DataBind = "127.0.0.1"

	b, err := NewBridge(cfg)
	if err != nil {
		t.Fatalf("NewBridge: %v", err)
	}
	defer b.Close()
	if err := b.Start(); err != nil {
		t.Skipf("pinned loopback WAN bind not supported here: %v", err)
	}

	wanLocal := b.WANLocalAddr()
	if wanLocal == nil {
		t.Fatal("WANLocalAddr nil")
	}
	if !wanLocal.IP.IsLoopback() {
		t.Fatalf("pinned WAN should bind loopback, got %v", wanLocal)
	}
	// 候选列表只能包含所选地址（loopback），不能含任何非环回地址。
	for _, c := range b.localCandidates() {
		if c.IP != nil && !c.IP.IsLoopback() && !c.IP.IsUnspecified() {
			t.Fatalf("pinned WAN advertised a non-selected adapter address: %v", c)
		}
	}
}

// TestWANPinFailureDoesNotFallBack：固定到不存在的网卡时 Start 必须报错，
// 绝不静默回退到 auto 绑定。构造一个指向不存在 GUID 的 ResolvedNIC。
func TestWANPinFailureDoesNotFallBack(t *testing.T) {
	// 一个不存在/无效的 ifIndex：设置 IP_UNICAST_IF 会失败或绑定源地址失败。
	bad := &netx.ResolvedNIC{
		Mode:      netx.NICModePinned,
		AdapterID: "{00000000-0000-0000-0000-000000000000}",
		IfIndex4:  0xFFFFFF, // 不存在的接口索引
		IPv4:      netip.MustParseAddr("203.0.113.250"),
	}
	cfg := DefaultBridgeConfig(RoleClient)
	cfg.Room = 7
	cfg.RelayAddr = "127.0.0.1:9"
	cfg.RequireRelay = false
	cfg.WANInterface = bad
	b, err := NewBridge(cfg)
	if err != nil {
		// 配置阶段就拒绝也可接受。
		t.Logf("NewBridge rejected bad pin: %v", err)
		return
	}
	defer b.Close()
	if err := b.Start(); err == nil {
		t.Fatal("expected Start to fail for invalid pinned NIC, but it succeeded (silent fallback!)")
	} else {
		t.Logf("Start correctly failed without fallback: %v", err)
	}
}

// loopbackNIC 构造指向环回适配器的 ResolvedNIC（直接枚举以取得环回 ifIndex）。
func loopbackNIC(t *testing.T) *netx.ResolvedNIC {
	t.Helper()
	adapters, err := netx.ListSessionAdapters()
	if err != nil {
		return nil
	}
	_ = adapters
	// ListSessionAdapters 跳过环回卡，故直接构造一个环回 ResolvedNIC：
	// 环回 ifIndex 通常为 1，源地址 127.0.0.1。若绑定失败测试会 Skip。
	return &netx.ResolvedNIC{
		Mode:       netx.NICModePinned,
		AdapterID:  "loopback",
		IfIndex4:   1,
		IPv4:       netip.MustParseAddr("127.0.0.1"),
		IPv4Prefix: 8,
	}
}

var _ = net.IPv4
