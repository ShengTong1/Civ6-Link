package netx

import (
	"context"
	"net"
	"net/netip"
	"testing"
	"time"
)

func TestLiveLocalChecks(t *testing.T) {
	for _, target := range []string{"127.0.0.1", "::1"} {
		t.Run(target, func(t *testing.T) {
			a := netip.MustParseAddr(target)
			c, err := net.ListenUDP("udp", net.UDPAddrFromAddrPort(netip.AddrPortFrom(a, 0)))
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			var r Responder
			go r.serve(c)
			p := probeOnePortGo(context.Background(), a, c.LocalAddr().(*net.UDPAddr).Port, time.Second)
			if !success(p) || p.Resp.ResponderKind != ResponderGUI {
				t.Fatalf("%+v", p)
			}
		})
	}
}
func TestCancellation(t *testing.T) {
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	p := probeOnePortGo(ctx, netip.MustParseAddr("127.0.0.1"), c.LocalAddr().(*net.UDPAddr).Port, time.Second)
	if success(p) || time.Since(start) > time.Second/2 {
		t.Fatal("cancel failed")
	}
}
