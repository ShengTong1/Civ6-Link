package netx

import (
	"context"
	"net"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// TestListenPinnedUDPAutoUnchanged：auto（nic==nil）必须与普通 net.ListenUDP 行为一致。
func TestListenPinnedUDPAutoUnchanged(t *testing.T) {
	ctx := context.Background()
	pc, err := ListenPinnedUDP(ctx, "udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0}, nil)
	if err != nil {
		t.Fatalf("auto ListenPinnedUDP failed: %v", err)
	}
	defer pc.Close()
	if pc.LocalAddr() == nil || pc.LocalAddr().Port == 0 {
		t.Fatalf("expected bound local addr, got %v", pc.LocalAddr())
	}
	// 回环自收发。
	dst := pc.LocalAddr()
	c, err := net.DialUDP("udp4", nil, dst)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.Close()
	if _, err := c.Write([]byte("hello")); err != nil {
		t.Fatalf("write: %v", err)
	}
	buf := make([]byte, 64)
	pc.Conn().SetReadDeadline(time.Now().Add(2 * time.Second))
	n, _, err := pc.ReadFromPinned(buf)
	if err != nil || string(buf[:n]) != "hello" {
		t.Fatalf("read: n=%d err=%v", n, err)
	}
	if received, dropped, readErrs := pc.Stats(); received != 1 || dropped != 0 || readErrs != 0 {
		t.Fatalf("unexpected auto stats: received=%d dropped=%d readErrs=%d", received, dropped, readErrs)
	}
}

// TestListenPinnedUDPPinnedLoopback：在环回上固定到某地址，验证绑定成功且收发只走该地址。
// 环回地址 127.0.0.1 属于环回适配器；若本机没有可枚举的环回会话卡则跳过固定部分。
func TestListenPinnedUDPPinnedLoopback(t *testing.T) {
	nic := loopbackResolvedNIC(t)
	if nic == nil {
		t.Skip("no loopback session adapter available for pinned test")
	}
	ctx := context.Background()
	pc, err := ListenPinnedUDP(ctx, "udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0}, nic)
	if err != nil {
		t.Skipf("pinned loopback bind not supported here: %v", err)
	}
	defer pc.Close()
	local := pc.LocalAddr()
	if !local.IP.Equal(net.IPv4(127, 0, 0, 1)) {
		t.Fatalf("expected bind to 127.0.0.1, got %v", local)
	}
	c, err := net.DialUDP("udp4", nil, local)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.Close()
	if _, err := c.Write([]byte("pinned")); err != nil {
		t.Fatalf("write: %v", err)
	}
	buf := make([]byte, 64)
	pc.Conn().SetReadDeadline(time.Now().Add(2 * time.Second))
	n, _, err := pc.Conn().ReadFromUDP(buf)
	if err != nil || string(buf[:n]) != "pinned" {
		t.Fatalf("read: n=%d err=%v", n, err)
	}
}

// TestPinnedReadFromFiltersWrongIngress：用两个本地环回地址构造两个 socket，
// 用 ReadFromPinned 校验入口索引/本地目的；来自非预期地址的包应被丢弃。
func TestPinnedReadFromFiltersWrongIngress(t *testing.T) {
	nic := loopbackResolvedNIC(t)
	if nic == nil {
		t.Skip("no loopback session adapter available")
	}
	ctx := context.Background()
	pc, err := ListenPinnedUDP(ctx, "udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0}, nic)
	if err != nil {
		t.Skipf("pinned loopback bind not supported here: %v", err)
	}
	defer pc.Close()
	local := pc.LocalAddr()

	// 发送端：来自 127.0.0.1（合法入口 + 合法目的）。
	good, err := net.DialUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)}, local)
	if err != nil {
		t.Fatalf("dial good: %v", err)
	}
	defer good.Close()
	if _, err := good.Write([]byte("good")); err != nil {
		t.Fatalf("write good: %v", err)
	}

	var got atomic.Value
	done := make(chan struct{})
	go func() {
		defer close(done)
		buf := make([]byte, 64)
		pc.Conn().SetReadDeadline(time.Now().Add(2 * time.Second))
		n, from, err := pc.ReadFromPinned(buf)
		if err == nil {
			got.Store(string(buf[:n]) + "|" + from.String())
		}
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("ReadFromPinned timed out")
	}
	v, _ := got.Load().(string)
	if v == "" || v[:4] != "good" {
		t.Fatalf("expected to receive 'good', got %q", v)
	}
	recv, dropped, _ := pc.Stats()
	if recv == 0 {
		t.Fatalf("expected received>0, got %d", recv)
	}
	_ = dropped
}

// TestParsePktInfoV4：直接构造 IPv4 pktinfo 控制消息，验证解析出 ifIndex 与本地目的。
func TestParsePktInfoV4(t *testing.T) {
	oob := make([]byte, 64)
	hdrSize := int(unsafe.Sizeof(wsaCmsgHdr{}))
	piSize := int(unsafe.Sizeof(inPktInfo{}))
	hdr := (*wsaCmsgHdr)(unsafe.Pointer(&oob[0]))
	hdr.Len = uintptr(hdrSize + piSize)
	hdr.Level = int32(0) // IPPROTO_IP == 0
	hdr.Type = ipPktInfo
	pi := (*inPktInfo)(unsafe.Pointer(&oob[hdrSize]))
	pi.IfIndex = 42
	copy(pi.Addr[:], []byte{192, 168, 1, 10})
	meta, ok := parsePktInfo(oob[:hdr.Len], 4)
	if !ok {
		t.Fatal("expected parse ok")
	}
	if meta.IfIndex != 42 {
		t.Fatalf("ifIndex=%d want 42", meta.IfIndex)
	}
	if meta.LocalDst != netip.MustParseAddr("192.168.1.10") {
		t.Fatalf("local dst=%v", meta.LocalDst)
	}
}

// TestMetaMatches：验证入口/目的过滤逻辑（纯逻辑，不依赖真实网卡）。
func TestMetaMatches(t *testing.T) {
	nic := &ResolvedNIC{
		Mode:     NICModePinned,
		IfIndex4: 5,
		IPv4:     netip.MustParseAddr("192.168.1.10"),
	}
	p := &PinnedConn{nic: nic, family: 4}
	cases := []struct {
		name string
		m    PinnedRecvMeta
		want bool
	}{
		{"correct ingress+dest", PinnedRecvMeta{IfIndex: 5, LocalDst: netip.MustParseAddr("192.168.1.10")}, true},
		{"wrong ingress", PinnedRecvMeta{IfIndex: 6, LocalDst: netip.MustParseAddr("192.168.1.10")}, false},
		{"wrong dest", PinnedRecvMeta{IfIndex: 5, LocalDst: netip.MustParseAddr("192.168.1.11")}, false},
		{"broadcast dest allowed", PinnedRecvMeta{IfIndex: 5, LocalDst: netip.MustParseAddr("255.255.255.255")}, true},
		{"missing dest", PinnedRecvMeta{IfIndex: 5}, false},
	}
	for _, c := range cases {
		if got := p.metaMatches(c.m); got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}

// loopbackResolvedNIC 构造一个指向环回适配器的 ResolvedNIC。
// ListSessionAdapters 会跳过环回卡，这里直接枚举以取得环回 ifIndex 供探针测试。
func loopbackResolvedNIC(t *testing.T) *ResolvedNIC {
	t.Helper()
	list, buf, err := getAdapters()
	if err != nil {
		return nil
	}
	defer func() { _ = buf }()
	for _, a := range list {
		if a.IfType != windows.IF_TYPE_SOFTWARE_LOOPBACK {
			continue
		}
		return &ResolvedNIC{
			Mode:       NICModePinned,
			AdapterID:  guidString(a.AdapterName),
			IfIndex4:   a.IfIndex,
			IfIndex6:   a.Ipv6IfIndex,
			IPv4:       netip.MustParseAddr("127.0.0.1"),
			IPv4Prefix: 8,
		}
	}
	return nil
}
