package netx

import (
	"context"
	"net"
	"net/netip"
	"testing"
	"time"
)

func TestMismatchedEcho(t *testing.T) {
	c, e := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if e != nil {
		t.Fatal(e)
	}
	defer c.Close()
	go func() {
		b := make([]byte, 100)
		n, addr, e := c.ReadFromUDPAddrPort(b)
		if e != nil {
			return
		}
		seq, stamp, ok := ParseProbeReq(b[:n])
		if !ok {
			return
		}
		c.WriteToUDPAddrPort(BuildProbeResp(&ProbeResp{Seq: seq, EchoTsMs: stamp + 1, ResponderKind: ResponderGUI}), addr)
	}()
	addr := c.LocalAddr().(*net.UDPAddr).AddrPort()
	if success(probeOnePortGo(context.Background(), addr.Addr(), int(addr.Port()), 200*time.Millisecond)) {
		t.Fatal("mismatched echo accepted")
	}
}
func TestVirtualRoute(t *testing.T) {
	adapters := []AdapterInfo{
		{Name: "Ethernet", Up: true, IPv4: []string{"192.168.8.3"}},
		{Name: "Radmin VPN", Up: true, IPv4: []string{"26.1.2.3"}},
		{Name: "Hamachi", Up: false, IPv4: []string{"25.1.2.3"}},
	}
	for _, test := range []struct {
		target, local string
		want          bool
	}{
		{"26.3.4.5", "192.168.8.3", false}, {"26.3.4.5", "26.1.2.3", true},
		{"26.3.4.5", "26.1.2.4", false}, {"25.8.7.6", "25.1.2.3", false}, {"25.8.7.6", "26.1.2.3", false}} {
		if virtualRoute(netip.MustParseAddr(test.target), netip.MustParseAddr(test.local), adapters) != test.want {
			t.Errorf("wrong route decision: %+v", test)
		}
	}
}
