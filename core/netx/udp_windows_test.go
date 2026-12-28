package netx

import (
	"context"
	"errors"
	"net"
	"net/netip"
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
	if _, err := pc.WriteToPinned([]byte("hello"), pc.LocalAddr()); err != nil {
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

func TestListenPinnedUDPPinnedLoopback(t *testing.T) {
	nic := loopbackResolvedNIC(t)
	if nic == nil {
		t.Skip("no loopback session adapter available for pinned test")
	}
	for _, tt := range []struct {
		network    string
		addr       netip.Addr
		i          uint32
		level, opt int
	}{
		{"udp4", nic.IPv4, nic.IfIndex4, windows.IPPROTO_IP, ipUnicastIf},
		{"udp6", nic.IPv6, nic.IfIndex6, windows.IPPROTO_IPV6, ipv6UnicastIf},
	} {
		t.Run(tt.network, func(t *testing.T) {
			if tt.i == 0 || !tt.addr.IsValid() {
				t.Skip("loopback address family unavailable")
			}
			pc, err := ListenPinnedUDP(context.Background(), tt.network, nil, nic)
			if err != nil {
				t.Fatal(err)
			}
			defer pc.Close()
			local := pc.LocalAddr()
			if local.AddrPort().Addr().Unmap() != tt.addr {
				t.Fatalf("bound to %s, want %s", local, tt.addr)
			}
			raw, err := pc.Conn().SyscallConn()
			if err != nil {
				t.Fatal(err)
			}
			var got int
			var optionErr error
			if err := raw.Control(func(fd uintptr) {
				got, optionErr = windows.GetsockoptInt(windows.Handle(fd), tt.level, tt.opt)
			}); err != nil {
				t.Fatal(err)
			}
			if optionErr != nil || uint32(got) != tt.i {
				t.Fatalf("unicast interface read-back=%d want=%d: %v", got, tt.i, optionErr)
			}
			if err := pc.Conn().SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
				t.Fatal(err)
			}
			if _, err := pc.WriteToPinned([]byte("pinned"), local); err != nil {
				t.Fatal(err)
			}
			buf := make([]byte, 64)
			n, from, err := pc.ReadFromPinned(buf)
			if err != nil || from.AddrPort().Addr().Unmap() != tt.addr || string(buf[:n]) != "pinned" {
				t.Fatalf("read n=%d from=%v: %v", n, from, err)
			}
		})
	}
}

func TestPinnedUDPFailsClosed(t *testing.T) {
	nic := loopbackResolvedNIC(t)
	if nic == nil {
		t.Skip("no loopback adapter")
	}
	wrongSource := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 2)}
	if _, err := ListenPinnedUDP(context.Background(), "udp4", wrongSource, nic); !errors.Is(err, ErrNICStaleAddr) {
		t.Fatalf("wrong source: %v", err)
	}
	bad := *nic
	bad.IfIndex4 = 0
	if _, err := ListenPinnedUDP(context.Background(), "udp4", nil, &bad); !errors.Is(err, ErrNICDown) {
		t.Fatalf("zero index: %v", err)
	}
	if err := checkPinnedRoute(&net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)}, 4, 0xffffffff); !errors.Is(err, windows.WSAENETUNREACH) {
		t.Fatalf("route interface mismatch: %v", err)
	}
}

func TestPinnedUDPRejectsMismatchedPacketInfo(t *testing.T) {
	nic := loopbackResolvedNIC(t)
	if nic == nil {
		t.Skip("no loopback adapter")
	}
	pc, err := ListenPinnedUDP(context.Background(), "udp4", nil, nic)
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	sender, err := net.DialUDP("udp4", nil, pc.LocalAddr())
	if err != nil {
		t.Fatal(err)
	}
	defer sender.Close()
	for _, tt := range []struct {
		name  string
		index uint32
		addr  netip.Addr
	}{
		{"different ingress", nic.IfIndex4 + 1, nic.IPv4},
		{"different destination", nic.IfIndex4, netip.MustParseAddr("127.0.0.2")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// Keep the actual socket on loopback to obtain kernel-generated pktinfo.
			// Alter the expected metadata independently of the packet's real arrival.
			pc.nic.IfIndex4, pc.nic.IPv4 = tt.index, tt.addr
			_, previous, _ := pc.Stats()
			if _, err := sender.Write([]byte("mismatched")); err != nil {
				t.Fatal(err)
			}
			if err := pc.Conn().SetReadDeadline(time.Now().Add(400 * time.Millisecond)); err != nil {
				t.Fatal(err)
			}
			_, _, err := pc.ReadFromPinned(make([]byte, 64))
			if timeout, ok := err.(net.Error); !ok || !timeout.Timeout() {
				t.Fatalf("expected timeout after dropping datagram: %v", err)
			}
			received, dropped, _ := pc.Stats()
			if received != 0 || dropped != previous+1 {
				t.Fatalf("received=%d dropped=%d, want 0/%d", received, dropped, previous+1)
			}
		})
	}
}

func TestPinnedRouteRejectsLessSpecificFallback(t *testing.T) {
	if unsafe.Sizeof(ipForwardRow{}) != 104 || unsafe.Offsetof(ipForwardRow{}.prefixBits) != 40 ||
		unsafe.Offsetof(ipForwardTable{}.first) != 8 {
		t.Fatal("route row layout differs from MIB_IPFORWARD_ROW2")
	}
	for _, test := range []struct {
		family uint16
		prefix string
		dest   string
		bits   uint8
	}{
		{windows.AF_INET, "26.0.0.0", "26.197.96.55", 8},
		{windows.AF_INET6, "fd00:4000::", "fd00:4001::1", 19},
	} {
		rows := []ipForwardRow{
			{index: 14, prefix: windows.RawSockaddrInet6{Family: test.family}},
			{index: 17, prefix: windows.RawSockaddrInet6{Family: test.family}, prefixBits: test.bits},
		}
		prefix := netip.MustParseAddr(test.prefix)
		if prefix.Is4() {
			(*windows.RawSockaddrInet4)(unsafe.Pointer(&rows[1].prefix)).Addr = prefix.As4()
		} else {
			rows[1].prefix.Addr = prefix.As16()
		}
		dest := netip.MustParseAddr(test.dest)
		if pinnedRouteMatches(rows, dest, test.family, 14) || !pinnedRouteMatches(rows, dest, test.family, 17) {
			t.Fatalf("%s: expected only the interface with the most-specific route", dest)
		}
	}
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
		{"missing ingress", PinnedRecvMeta{LocalDst: netip.MustParseAddr("192.168.1.10")}, false},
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
			IPv6:       netip.MustParseAddr("::1"),
		}
	}
	return nil
}
