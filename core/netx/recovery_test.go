package netx

import (
	"context"
	"net"
	"net/netip"
	"testing"
	"time"
)

// Exercise actual UDP retry, a foreign sequence, partial availability and recovery.
func TestRealDatagramRetryAndRecovery(t *testing.T) {
	target := netip.MustParseAddr("127.0.0.1")
	endpoint := func() *net.UDPConn {
		c, e := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if e != nil {
			t.Fatal(e)
		}
		t.Cleanup(func() { c.Close() })
		return c
	}
	g := endpoint()
	d := endpoint()
	go func() {
		buf := make([]byte, 1024)
		g.SetReadDeadline(time.Now().Add(3 * time.Second))
		for i := 0; i < 3; i++ {
			n, who, e := g.ReadFromUDPAddrPort(buf)
			if e != nil {
				return
			}
			seq, stamp, ok := ParseProbeReq(buf[:n])
			if !ok {
				continue
			}
			if i == 0 {
				continue
			}
			if i == 1 {
				seq += 103
			}
			g.WriteToUDPAddrPort(BuildProbeResp(&ProbeResp{Seq: seq, EchoTsMs: stamp, ResponderKind: ResponderGUI, ObsAddr: who}), who)
		}
	}()
	get := func(c *net.UDPConn, limit time.Duration) PortProbe {
		return probeOnePortGo(context.Background(), target, c.LocalAddr().(*net.UDPAddr).Port, limit)
	}
	game := get(g, 2300*time.Millisecond)
	partial := Result{Game: game, Discovery: get(d, 150*time.Millisecond)}
	if partial.Grade() != Partial {
		t.Fatal(partial.Details())
	}
	var r Responder
	go r.serve(d)
	partial.Discovery = get(d, time.Second)
	if partial.Grade() != Helper {
		t.Fatal("recovery failed")
	}
}
