package lan

import (
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func TestReplayExpiryAndRelease(t *testing.T) {
	ip := netip.MustParseAddr("127.0.0.1")
	addr := net.UDPAddrFromAddrPort(netip.AddrPortFrom(ip, 0))
	c, e := net.ListenUDP("udp4", addr)
	if e != nil {
		t.Fatal(e)
	}
	target := c.LocalAddr().(*net.UDPAddr)
	sender, e := net.DialUDP("udp4", nil, target)
	if e != nil {
		c.Close()
		t.Fatal(e)
	}
	defer sender.Close()
	h := &Host{conn: c, Until: time.Now().Add(510 * time.Millisecond), done: make(chan struct{})}
	defer h.Close()
	if e = c.SetReadDeadline(h.Until); e != nil {
		t.Fatal(e)
	}
	var i invite
	i.peer = netip.MustParsePrefix("127.0.0.2/8")
	go h.serve(i)
	p := request(i.key, 96, false)
	sender.Write(p)
	b := make([]byte, 200)
	sender.SetReadDeadline(time.Now().Add(time.Second))
	n, e := sender.Read(b)
	if e != nil || !valid(i.key, b[:n], true) {
		t.Fatal("first response", e)
	}
	sender.Write(p)
	select {
	case <-h.Done():
	case <-time.After(time.Second * 2):
		t.Fatal("host still alive")
	}
	if h.Direct.Load() != 1 {
		t.Fatal("replayed request answered")
	}
	h.Close()
	c2, e := net.ListenUDP("udp4", target)
	if e != nil {
		t.Fatal("port not released", e)
	}
	c2.Close()
}
func TestPartialResults(t *testing.T) {
	for _, tc := range []struct {
		r        Report
		contains string
	}{
		{Report{Sent: 20}, "未确认单播"},
		{Report{Sent: 20, Samples: 20}, "尚未测试广播"},
		{Report{Sent: 20, Samples: 20, GroupSent: 3}, "定向广播未确认"},
		{Report{Sent: 20, Samples: 9, GroupSent: 3, Group: 3}, "有缺失"},
		{Report{Sent: 20, Samples: 20, GroupSent: 3, Group: 3}, "可尝试"},
	} {
		if !strings.Contains(tc.r.Summary(), tc.contains) {
			t.Fatal(tc.r.Summary())
		}
	}
}
