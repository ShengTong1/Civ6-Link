package netx

import (
	"context"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func TestDualStackDoesNotMergeEndpoints(t *testing.T) {
	ips := []netip.Addr{netip.MustParseAddr("2001:db8::1"), netip.MustParseAddr("192.0.2.1")}
	fake := func(_ context.Context, ip netip.Addr, p int, _ time.Duration) PortProbe {
		if (p == GamePort) == ip.Is6() {
			return PortProbe{Port: p, Resp: &ProbeResp{ResponderKind: ResponderDLL, LobbyActive: true}}
		}
		return PortProbe{Port: p, Outcome: ProbeTimeout}
	}
	a := measure(context.Background(), ips, fake)
	if len(a) != 2 || a[0].Grade() != Partial || a[1].Grade() != Partial {
		t.Fatal(a)
	}
	ips = append(ips, ips[1], netip.MustParseAddr("127.0.0.1"))
	if len(candidates(ips)) != 2 {
		t.Fatal("bad candidate selection")
	}
}
func TestSeparateFamilies(t *testing.T) {
	ips := []netip.Addr{netip.MustParseAddr("2001:db8::10"), netip.MustParseAddr("192.0.2.6")}
	for _, v6 := range []bool{true, false} {
		a := measure(context.Background(), ips, func(_ context.Context, ip netip.Addr, p int, _ time.Duration) PortProbe {
			if ip.Is6() == v6 {
				return PortProbe{Port: p, Resp: &ProbeResp{ResponderKind: ResponderGUI}}
			}
			return PortProbe{Port: p, Outcome: ProbeNoRoute}
		})
		if a[0].Addr.Is6() != v6 || a[0].Grade() != Helper || a[1].Grade() != None {
			t.Fatalf("%+v", a)
		}
	}
}
func TestGrades(t *testing.T) {
	ok := PortProbe{Resp: &ProbeResp{ResponderKind: ResponderDLL, LobbyActive: true}}
	helper := PortProbe{Resp: &ProbeResp{ResponderKind: ResponderGUI}}
	waiting := PortProbe{Resp: &ProbeResp{ResponderKind: ResponderDLL}}
	for _, c := range []struct {
		x, y PortProbe
		want int
	}{{ok, ok, Lobby}, {ok, helper, Helper}, {waiting, waiting, Waiting}, {waiting, ok, Waiting}, {ok, PortProbe{}, Partial}, {PortProbe{}, PortProbe{}, None}} {
		if g := (Result{Game: c.x, Discovery: c.y}).Grade(); g != c.want {
			t.Errorf("got %d want %d", g, c.want)
		}
	}
}
func TestInviteOmitPlainIP(t *testing.T) {
	addr := "192.168.10.9"
	code, _ := EncodeShareCode(netip.MustParseAddr(addr))
	text := InviteText(addr, code)
	if strings.Contains(text, addr) {
		t.Fatal("extra address")
	}
	got, err := ParseHostInput(text)
	if err != nil || got.Host != addr {
		t.Fatal(got, err)
	}
}
