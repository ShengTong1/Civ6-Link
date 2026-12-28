package lan

import (
	"context"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func testNet(ip string, n int, name string) Network {
	return Network{netip.PrefixFrom(netip.MustParseAddr(ip), n), name}
}
func TestRoute(t *testing.T) {
	a := testNet("26.1.2.3", 8, "Radmin VPN")
	r := testNet("26.2.3.4", 8, "Radmin VPN")
	eth := testNet("192.168.8.1", 24, "Ethernet")
	for _, c := range []struct {
		peer, local Network
		ok          bool
	}{
		{a, r, true}, {a, eth, false}, {a, a, false}, {a, testNet("26.2.3.4", 8, "Ethernet"), false},
		{eth, testNet("192.168.8.10", 24, "Wi-Fi"), true}, {eth, testNet("192.168.8.10", 16, "Wi-Fi"), false},
		{testNet("192.168.8.255", 24, "Ethernet"), eth, false}, {testNet("192.168.8.0", 24, "Ethernet"), eth, false},
		{testNet("8.8.8.8", 24, "Wi-Fi"), testNet("8.8.8.9", 24, "Wi-Fi"), false},
	} {
		if (route(c.peer.Prefix, c.local) == nil) != c.ok {
			t.Errorf("bad routing decision %v", c)
		}
	}
	if broadcast(eth.Prefix).String() != "192.168.8.255" || broadcast(a.Prefix).String() != "26.255.255.255" {
		t.Fatal("broadcast")
	}
}
func TestCode(t *testing.T) {
	n := testNet("192.168.0.11", 24, "LAN")
	a, e := newInvite(n)
	if e != nil {
		t.Fatal(e)
	}
	b, e := parse(a.code())
	if e != nil || a != b {
		t.Fatal("roundtrip")
	}
	other, _ := newInvite(n)
	if a.key == other.key {
		t.Fatal("key reuse")
	}
	for _, bad := range []string{"", "ICV6-AAAA-BBBB", a.code() + "1", strings.ToLower(a.code()), a.code()[:10]} {
		if _, e := parse(bad); e == nil {
			t.Fatal("accepted malformed invitation")
		}
	}
}
func TestFrame(t *testing.T) {
	var key, other [16]byte
	other[1] = 2
	for _, size := range []int{96, 512, 1104, 1280} {
		p := request(key, size, false)
		if !valid(key, p, false) || valid(other, p, false) || valid(key, p, true) {
			t.Fatal("bad request validation")
		}
		q := response(key, p)
		if !valid(key, q, true) || valid(key, q, false) || len(q) != len(p) {
			t.Fatal("bad response validation")
		}
		p[len(p)-1] ^= 1
		if valid(key, p, false) {
			t.Fatal("corrupt")
		}
	}
}
func TestRealRoundtrip(t *testing.T) {
	ip := netip.MustParseAddr("127.0.0.1")
	bind := func() *net.UDPConn {
		c, e := net.ListenUDP("udp4", net.UDPAddrFromAddrPort(netip.AddrPortFrom(ip, 0)))
		if e != nil {
			t.Fatal(e)
		}
		t.Cleanup(func() { c.Close() })
		return c
	}
	server, client := bind(), bind()
	target := server.LocalAddr().(*net.UDPAddr).AddrPort()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second*3)
	defer cancel()
	var key [16]byte
	go func(key [16]byte) {
		b := make([]byte, 1400)
		for {
			n, from, e := server.ReadFromUDPAddrPort(b)
			if e != nil {
				return
			}
			if valid(key, b[:n], false) {
				server.WriteToUDPAddrPort(response(key, b[:n]), from)
			}
		}
	}(key)
	for _, size := range []int{96, 512, 1104, 1280} {
		if _, ok := exchange(ctx, client, target, target, key, size, false); !ok {
			t.Fatal("missing reply")
		}
	}
	key[2] = 1
	if _, ok := exchange(ctx, client, target, target, key, 96, false); ok {
		t.Fatal("foreign key")
	}
	cancel()
	if _, ok := exchange(ctx, client, target, target, key, 96, false); ok {
		t.Fatal("cancelled")
	}
}
