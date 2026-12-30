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
	for range a.Addrs {
		if got, _ := a.PrimaryAddr(6); got.String() != "2408::3" {
			t.Fatal(got)
		}
		a.Addrs = append(a.Addrs[1:], a.Addrs[0])
	}
	a.Addrs = a.Addrs[:3]
	if got, _ := a.PrimaryAddr(6); got.String() != "2408::2" {
		t.Fatal(got)
	}
	a.Addrs = a.Addrs[:2]
	if got, _ := a.PrimaryAddr(6); got.String() != "fd12::1" {
		t.Fatal(got)
	}
}
