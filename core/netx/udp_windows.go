package netx

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Winsock 常量（x/sys 未导出）。
const (
	ipUnicastIf     = 31 // IP_UNICAST_IF
	ipv6UnicastIf   = 31 // IPV6_UNICAST_IF
	ipv6RecvPktInfo = 19 // IPV6_RECVPKTINFO
	ipv6PktInfo     = 19 // IPV6_PKTINFO (level IPPROTO_IPV6)
	ipPktInfo       = 19 // IP_PKTINFO (level IPPROTO_IP) — 与 x/sys IP_PKTINFO 一致
)

// WSACMSGHDR 是 Winsock 控制消息头。注意：cmsg_len 是 SIZE_T（x64 为 8 字节），
// 不是 BSD 的 socklen_t；用 uintptr 表达。
type wsaCmsgHdr struct {
	Len   uintptr
	Level int32
	Type  int32
}

// inPktInfo 对应 Windows IN_PKTINFO 在控制消息中的实际布局。
// 注意：Windows 在 WSARecvMsg/ReadMsgUDP 的 cmsg 中实际只交付前 8 字节
// { IN_ADDR ipi_addr; ULONG ipi_ifindex; }（ipi_spec_dst 未随收包返回）。
// 收包时 ipi_addr 即本地目的地址，ipi_ifindex 即入口接口索引。
type inPktInfo struct {
	Addr    [4]byte // 本地目的地址（收包时）
	IfIndex uint32
}

// in6PktInfo 对应 Windows IN6_PKTINFO。
type in6PktInfo struct {
	Addr    [16]byte
	IfIndex uint32
}

// PinnedRecvMeta 是一次受控接收得到的入口元数据。
type PinnedRecvMeta struct {
	IfIndex  uint32     // 入口接口索引（IPv4 为 IfIndex4，IPv6 为 IfIndex6）
	LocalDst netip.Addr // 本地目的地址（用于过滤错误目的）
}

// PinnedConn 是一个绑定了指定网卡出口的 UDP 连接，接收时校验入口索引与本地目的。
type PinnedConn struct {
	conn   *net.UDPConn
	nic    *ResolvedNIC
	family int // 4 or 6

	mu       sync.Mutex
	dropped  uint64 // 入口/目的不匹配被丢弃的包数
	received uint64 // 通过校验的包数
	readErrs uint64
}

// Conn returns the underlying socket for deadline and buffer configuration.
// Use WriteToPinned and ReadFromPinned for datagrams.
func (p *PinnedConn) Conn() *net.UDPConn { return p.conn }

// WriteToPinned sends a datagram with the selected source address and interface.
func (p *PinnedConn) WriteToPinned(buf []byte, to *net.UDPAddr) (int, error) {
	if p.conn == nil {
		return 0, net.ErrClosed
	}
	if p.nic == nil {
		return p.conn.WriteToUDP(buf, to)
	}
	if err := p.CheckDestination(to); err != nil {
		return 0, err
	}
	index := p.nic.IfIndex4
	if p.family == 6 {
		index = p.nic.IfIndex6
	}
	var storage struct {
		header wsaCmsgHdr
		data   in6PktInfo
	}
	control := unsafe.Slice((*byte)(unsafe.Pointer(&storage)), unsafe.Sizeof(storage))
	hdr := &storage.header
	hdrSize := unsafe.Sizeof(*hdr)
	hdr.Type = ipPktInfo
	if p.family == 4 {
		pi := (*inPktInfo)(unsafe.Pointer(&control[hdrSize]))
		*pi = inPktInfo{Addr: p.nic.IPv4.As4(), IfIndex: p.nic.IfIndex4}
		hdr.Len = hdrSize + unsafe.Sizeof(*pi)
		hdr.Level = windows.IPPROTO_IP
	} else {
		pi := (*in6PktInfo)(unsafe.Pointer(&control[hdrSize]))
		*pi = in6PktInfo{Addr: p.nic.IPv6.As16(), IfIndex: p.nic.IfIndex6}
		hdr.Len = hdrSize + unsafe.Sizeof(*pi)
		hdr.Level = windows.IPPROTO_IPV6
		if dst := to.AddrPort().Addr(); dst.IsLinkLocalUnicast() || dst.IsLinkLocalMulticast() || dst.IsInterfaceLocalMulticast() {
			scoped := *to
			scoped.Zone = strconv.FormatUint(uint64(index), 10)
			to = &scoped
		}
	}
	n, _, err := p.conn.WriteMsgUDP(buf, control[:alignCmsg(hdr.Len)], to)
	return n, err
}

// CheckDestination preflights a destination without sending a datagram.
// WriteToPinned repeats the check because routes may change.
func (p *PinnedConn) CheckDestination(to *net.UDPAddr) error {
	if p.nic == nil {
		return nil
	}
	if to == nil {
		return net.InvalidAddrError("missing pinned UDP destination")
	}
	index := p.nic.IfIndex4
	if p.family == 6 {
		index = p.nic.IfIndex6
	}
	return checkPinnedRoute(to, p.family, index)
}

func alignCmsg(length uintptr) uintptr {
	align := unsafe.Alignof(wsaCmsgHdr{})
	return (length + align - 1) &^ (align - 1)
}

// LocalAddr returns the bound local address.
func (p *PinnedConn) LocalAddr() *net.UDPAddr {
	if p.conn == nil {
		return nil
	}
	return p.conn.LocalAddr().(*net.UDPAddr)
}

// Stats returns (received, dropped, readErrors).
func (p *PinnedConn) Stats() (received, dropped, readErrs uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.received, p.dropped, p.readErrs
}

// Close closes the underlying socket.
func (p *PinnedConn) Close() error {
	if p.conn == nil {
		return nil
	}
	return p.conn.Close()
}

// ListenPinnedUDP 在指定网卡上绑定 UDP socket。
//   - nic == nil 或 auto：等价于普通 net.ListenUDP（保持旧行为，不施加任何约束）。
//   - nic 固定：在 bind 前设置 IP_UNICAST_IF/IPV6_UNICAST_IF 与 IP_PKTINFO/IPV6_PKTINFO，
//     并绑定到所选源地址（family 4 用 IPv4，6 用 IPv6）。失败直接返回错误，绝不回退。
//
// network 取 "udp4" 或 "udp6"。local 指定绑定端口，显式 IP 必须与所选源地址一致。
func ListenPinnedUDP(ctx context.Context, network string, local *net.UDPAddr, nic *ResolvedNIC) (*PinnedConn, error) {
	if nic == nil {
		// auto：旧行为。
		c, err := net.ListenUDP(network, local)
		if err != nil {
			return nil, err
		}
		return &PinnedConn{conn: c}, nil
	}
	var family int
	switch network {
	case "udp4":
		family = 4
	case "udp6":
		family = 6
	default:
		return nil, fmt.Errorf("ListenPinnedUDP 仅支持 udp4/udp6，收到 %q", network)
	}
	if family == 4 && (!nic.IPv4.Is4() || nic.IPv4.IsUnspecified() || nic.IfIndex4 == 0) {
		return nil, fmt.Errorf("%w：所选网卡没有 IPv4 地址，无法建立 IPv4 WAN", ErrNICDown)
	}
	if family == 6 && (!nic.IPv6.Is6() || nic.IPv6.Is4In6() || nic.IPv6.IsUnspecified() || nic.IfIndex6 == 0) {
		return nil, fmt.Errorf("%w：所选网卡没有 IPv6 地址，无法建立 IPv6 WAN", ErrNICDown)
	}
	source := nic.IPv4
	zone := ""
	if family == 6 {
		source = nic.IPv6.WithZone("")
		if source.IsLinkLocalUnicast() {
			zone = strconv.FormatUint(uint64(nic.IfIndex6), 10)
		}
	}
	bindAddr := &net.UDPAddr{IP: source.AsSlice(), Zone: zone}
	if local != nil {
		if len(local.IP) != 0 && !local.IP.IsUnspecified() && !local.IP.Equal(bindAddr.IP) {
			return nil, fmt.Errorf("%w：%s 与所选源地址 %s 不同", ErrNICStaleAddr, local.IP, source)
		}
		if local.Zone != "" {
			if family != 6 {
				return nil, net.InvalidAddrError("IPv4 pinned source cannot have a zone")
			}
			if _, err := pinnedZone(source.WithZone(local.Zone), nic.IfIndex6); err != nil {
				return nil, err
			}
		}
		bindAddr.Port = local.Port
	}
	// Keep socket options, send metadata and the receive filter on one snapshot.
	selected := *nic
	nic = &selected

	lc := net.ListenConfig{
		Control: func(network, address string, c syscall.RawConn) error {
			var ctrlErr error
			err := c.Control(func(fd uintptr) {
				h := windows.Handle(fd)
				if family == 4 {
					// IP_UNICAST_IF 需要网络字节序的 ifIndex。
					v := nic.IPv4IfIndexNetworkOrder()
					if e := windows.SetsockoptInt(h, windows.IPPROTO_IP, ipUnicastIf, int(v)); e != nil {
						ctrlErr = fmt.Errorf("设置 IP_UNICAST_IF 失败：%w", e)
						return
					}
					// 开启 IP_PKTINFO 以便接收入口/目的元数据。
					if e := windows.SetsockoptInt(h, windows.IPPROTO_IP, ipPktInfo, 1); e != nil {
						ctrlErr = fmt.Errorf("开启 IP_PKTINFO 失败：%w", e)
						return
					}
				} else {
					// IPV6_UNICAST_IF 需要主机字节序的 ifIndex。
					if e := windows.SetsockoptInt(h, windows.IPPROTO_IPV6, ipv6UnicastIf, int(nic.IfIndex6)); e != nil {
						ctrlErr = fmt.Errorf("设置 IPV6_UNICAST_IF 失败：%w", e)
						return
					}
					if e := windows.SetsockoptInt(h, windows.IPPROTO_IPV6, ipv6RecvPktInfo, 1); e != nil {
						ctrlErr = fmt.Errorf("开启 IPV6_RECVPKTINFO 失败：%w", e)
						return
					}
				}
			})
			if err != nil {
				return err
			}
			return ctrlErr
		},
	}
	pc, err := lc.ListenPacket(ctx, network, bindAddr.String())
	if err != nil {
		return nil, fmt.Errorf("在所选网卡上绑定 WAN socket 失败：%w", err)
	}
	uc, ok := pc.(*net.UDPConn)
	if !ok {
		pc.Close()
		return nil, errors.New("ListenPacket 未返回 *net.UDPConn")
	}
	p := &PinnedConn{conn: uc, nic: nic, family: family}
	return p, nil
}

// ReadFromPinned 读取一个数据报。自动模式直接接收，固定模式解析入口元数据后校验：
//   - 入口 ifIndex 必须等于所选网卡的对应族 ifIndex；
//   - 本地目的地址必须属于所选网卡（单播严格匹配所选源地址）。
//
// 不匹配或缺元数据的包被丢弃并计数，函数继续等待下一个包，直到读到合法包或出错。
// 两种模式均遵守 SetReadDeadline。
// 返回远端地址、负载长度。buf 承载负载。
func (p *PinnedConn) ReadFromPinned(buf []byte) (n int, from *net.UDPAddr, err error) {
	if p.conn == nil {
		return 0, nil, net.ErrClosed
	}
	if p.nic == nil {
		n, from, err = p.conn.ReadFromUDP(buf)
		p.mu.Lock()
		if err != nil {
			p.readErrs++
		} else {
			p.received++
		}
		p.mu.Unlock()
		return n, from, err
	}
	// 控制缓冲：足够容纳一个 pktinfo 结构 + cmsghdr。
	oob := make([]byte, 128)
	for {
		nrecv, oobn, _, addr, rerr := p.conn.ReadMsgUDP(buf, oob)
		if rerr != nil {
			p.mu.Lock()
			p.readErrs++
			p.mu.Unlock()
			return 0, nil, rerr
		}
		meta, ok := parsePktInfo(oob[:oobn], p.family)
		if !ok {
			// 缺元数据：固定模式必须丢弃，绝不当作合法包。
			p.mu.Lock()
			p.dropped++
			p.mu.Unlock()
			continue
		}
		if !p.metaMatches(meta) {
			p.mu.Lock()
			p.dropped++
			p.mu.Unlock()
			continue
		}
		p.mu.Lock()
		p.received++
		p.mu.Unlock()
		return nrecv, addr, nil
	}
}

// metaMatches 校验入口索引与本地目的地址。
func (p *PinnedConn) metaMatches(m PinnedRecvMeta) bool {
	if p.nic == nil {
		return true
	}
	wantIdx := p.nic.IfIndex4
	if p.family == 6 {
		wantIdx = p.nic.IfIndex6
	}
	if wantIdx == 0 || m.IfIndex != wantIdx {
		return false
	}
	// 本地目的地址校验：单播必须严格匹配所选源地址；广播/组播在 v4 允许（定向广播）。
	if p.family == 4 {
		if !m.LocalDst.IsValid() {
			return false
		}
		if m.LocalDst.IsMulticast() || m.LocalDst == netip.AddrFrom4([4]byte{255, 255, 255, 255}) {
			return true // 广播目的允许（定向/有限广播）
		}
		if p.nic.HasIPv4() && m.LocalDst != p.nic.IPv4 {
			return false
		}
	} else {
		if !m.LocalDst.IsValid() {
			return false
		}
		if m.LocalDst.IsMulticast() {
			return true
		}
		if p.nic.HasIPv6() && m.LocalDst != p.nic.IPv6 {
			return false
		}
	}
	return true
}

// parsePktInfo 从控制消息缓冲中解析入口 ifIndex 与本地目的地址。
func parsePktInfo(oob []byte, family int) (PinnedRecvMeta, bool) {
	var meta PinnedRecvMeta
	hdrSize := int(unsafe.Sizeof(wsaCmsgHdr{}))
	off := 0
	for off+hdrSize <= len(oob) {
		hdr := (*wsaCmsgHdr)(unsafe.Pointer(&oob[off]))
		total := int(hdr.Len)
		if total < hdrSize || total > len(oob)-off {
			break
		}
		data := oob[off+hdrSize : off+total]
		if family == 4 && hdr.Level == int32(windows.IPPROTO_IP) && hdr.Type == ipPktInfo {
			if len(data) >= int(unsafe.Sizeof(inPktInfo{})) {
				pi := (*inPktInfo)(unsafe.Pointer(&data[0]))
				meta.IfIndex = pi.IfIndex
				meta.LocalDst = netip.AddrFrom4(pi.Addr)
				return meta, true
			}
		}
		if family == 6 && hdr.Level == int32(windows.IPPROTO_IPV6) && hdr.Type == ipv6PktInfo {
			if len(data) >= int(unsafe.Sizeof(in6PktInfo{})) {
				pi := (*in6PktInfo)(unsafe.Pointer(&data[0]))
				meta.IfIndex = pi.IfIndex
				meta.LocalDst = netip.AddrFrom16(pi.Addr)
				return meta, true
			}
		}
		off += int(alignCmsg(hdr.Len))
	}
	return meta, false
}

// PinnedUDPFamily 根据目标地址族返回 "udp4"/"udp6"。
func PinnedUDPFamily(ap netip.Addr) string {
	if ap.Is6() && !ap.Is4In6() {
		return "udp6"
	}
	return "udp4"
}
