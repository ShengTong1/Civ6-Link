package ui

import (
	"civlink/core/netx"
	"math"
	"net/netip"
	"testing"
)

func TestLANAdapterPriorityAndAutomaticAddress(t *testing.T) {
	adapter := func(name, ip string, metric, index uint32) netx.SessionAdapter {
		return netx.SessionAdapter{
			ID: name, Name: name, Up: true, Metric4: metric, IfIndex4: index,
			Addrs: []netx.SessionAddr{{Addr: netip.MustParseAddr(ip), DADOK: true}},
		}
	}
	options, auto := lanAdapterChoices([]netx.SessionAdapter{
		adapter("WLAN", "192.168.1.5", 30, 12),
		adapter("未报告", "192.168.1.6", 0, 13),
		adapter("缺少接口", "192.168.1.7", 1, 0),
		adapter("测试虚拟网", "26.1.1.8", 15, 14),
		adapter("无效指标", "192.168.1.9", math.MaxUint32, 16),
		adapter("公网接口", "198.51.100.8", 3, 17),
		adapter("自分配地址", "169.254.1.8", 1, 18),
		adapter("仅 IPv6", "2001:db8::8", 1, 19),
		{ID: "断开", Name: "断开", IfIndex4: 20},
	})
	if len(options) != 6 {
		t.Fatalf("got %d options", len(options))
	}
	if options[0].Name != "公网接口" || options[1].Name != "测试虚拟网" || options[2].Name != "WLAN" {
		t.Fatalf("valid IPv4 metrics did not sort ascending: %+v", options[:3])
	}
	for _, option := range options[3:] {
		if option.hasMetric() || option.cells()[2] != "未知" {
			t.Fatalf("unexpected metric label: %q", option.cells())
		}
	}
	if got := auto.cells(); got != [3]string{"测试虚拟网", "26.1.1.8", "15"} {
		t.Fatalf("automatic address ignored LAN eligibility or metric: %q", got)
	}
}

func TestRelayEndpointInput(t *testing.T) {
	for input, expected := range map[string]string{" ": defaultCloudEndpoint, " relay.example.com:34800 ": "relay.example.com:34800"} {
		if got, err := relayEndpoint(input); err != nil || got != expected {
			t.Fatalf("input %q produced %q, %v", input, got, err)
		}
	}
	if _, err := relayEndpoint("https://relay.example.com"); err == nil {
		t.Fatal("accepted a URL instead of a relay endpoint")
	}
}

func TestAutomaticNICRowHasNoDisplayDetails(t *testing.T) {
	row := autoNICRow()
	if row.cells != [3]string{"自动选择", "", ""} || !row.selection.IsAuto() {
		t.Fatalf("unexpected automatic row: %v", row.cells)
	}
}
