package netx

import (
	"net/netip"
	"testing"
)

func TestIPv6ScopeOrder(t *testing.T) {
	a := SessionAdapter{Up: true}
	for _, ip := range []string{"fe80::1", "fd12::1", "2408::2", "2408::1", "2408::3", "ff02::1"} {
		a.Addrs = append(a.Addrs, SessionAddr{Addr: netip.MustParseAddr(ip), DADOK: ip != "2408::1", Temporary: ip == "2408::2"})
	}
	// 稳定全球地址优先；同档按 IP 数值。
	for range a.Addrs {
		if got, _ := a.PrimaryAddr(6); got.String() != "2408::3" {
			t.Fatal(got)
		}
		a.Addrs = append(a.Addrs[1:], a.Addrs[0])
	}
	// 去掉稳定全球地址后，临时全球地址仍优先于 ULA 与链路本地（保证“桌面仍展示 Random 兜底”）。
	a.Addrs = a.Addrs[:3]
	if got, _ := a.PrimaryAddr(6); got.String() != "2408::2" {
		t.Fatal(got)
	}
	// 只有 ULA 与链路本地时，ULA 优先于链路本地。
	a.Addrs = []SessionAddr{a.Addrs[1], a.Addrs[0]}
	if got, _ := a.PrimaryAddr(6); got.String() != "fd12::1" {
		t.Fatal(got)
	}
	// DHCP 或明确静态全球地址压过 SLAAC（即使 IP 数值更大）。
	dhcp := SessionAddr{Addr: netip.MustParseAddr("2408::9"), DADOK: true, PrefixOrig: PrefixOriginDhcp, SuffixOrig: SuffixOriginDhcp, ValidFor: 86400, PreferredFor: 86400}
	slaac := SessionAddr{Addr: netip.MustParseAddr("2408::1"), DADOK: true, PrefixOrig: PrefixOriginRouterAdvertisement, SuffixOrig: SuffixOriginLinkLayer, ValidFor: ^uint32(0), PreferredFor: ^uint32(0)}
	b := SessionAdapter{Up: true, Addrs: []SessionAddr{slaac, dhcp}}
	if got, _ := b.PrimaryAddr(6); got.String() != "2408::9" {
		t.Fatal(got)
	}
}
