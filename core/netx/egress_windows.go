package netx

import (
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	egressIPHelper     = windows.NewLazySystemDLL("iphlpapi.dll")
	getIPForwardTable2 = egressIPHelper.NewProc("GetIpForwardTable2")
	freeIPForwardTable = egressIPHelper.NewProc("FreeMibTable")
)

// The route row matches the SDK's MIB_IPFORWARD_ROW2, including its trailing fields.
type ipForwardRow struct {
	_          [8]byte // InterfaceLuid
	index      uint32
	prefix     windows.RawSockaddrInet6 // SOCKADDR_INET union
	prefixBits uint8
	_          [3]byte
	_          windows.RawSockaddrInet6 // NextHop
	_          [32]byte                 // SitePrefixLength through Origin
}

type ipForwardTable struct {
	count uint32
	_     uint32 // 8-byte alignment of MIB_IPFORWARD_ROW2
	first ipForwardRow
}

// IP Helper can select a less specific route when an on-link peer becomes
// unreachable. Require both the effective interface and a most-specific
// route on the selected interface, before passing a datagram to Winsock.
func checkPinnedRoute(to *net.UDPAddr, family int, index uint32) error {
	dst := to.AddrPort().Addr().Unmap()
	af := uint16(windows.AF_INET)
	var sa windows.Sockaddr
	switch {
	case family == 4 && dst.Is4() && !dst.IsUnspecified():
		sa = &windows.SockaddrInet4{Addr: dst.As4()}
	case family == 6 && dst.Is6() && !dst.IsUnspecified():
		af = windows.AF_INET6
		zone, err := pinnedZone(dst, index)
		if err != nil {
			return err
		}
		sa = &windows.SockaddrInet6{Addr: dst.As16(), ZoneId: zone}
	default:
		return fmt.Errorf("invalid pinned UDP destination %v", to)
	}
	if !dst.IsMulticast() && dst != netip.AddrFrom4([4]byte{255, 255, 255, 255}) {
		var best uint32
		if err := windows.GetBestInterfaceEx(sa, &best); err != nil {
			return fmt.Errorf("pinned UDP route lookup for %s: %w", dst, err)
		}
		if best != index {
			return fmt.Errorf("pinned UDP destination %s uses interface %d, selected %d: %w", dst, best, index, windows.WSAENETUNREACH)
		}
	}
	var table *ipForwardTable
	status, _, _ := getIPForwardTable2.Call(uintptr(af), uintptr(unsafe.Pointer(&table)))
	if status != 0 {
		return fmt.Errorf("pinned UDP route table lookup: %w", syscall.Errno(status))
	}
	defer freeIPForwardTable.Call(uintptr(unsafe.Pointer(table)))
	rows := unsafe.Slice(&table.first, int(table.count))
	if !pinnedRouteMatches(rows, dst.WithZone(""), af, index) {
		return fmt.Errorf("pinned UDP destination %s has no most-specific route on interface %d: %w", dst, index, windows.WSAENETUNREACH)
	}
	return nil
}

func pinnedZone(dst netip.Addr, index uint32) (uint32, error) {
	if zone := dst.Zone(); zone != "" {
		if numeric, err := strconv.ParseUint(zone, 10, 32); err == nil {
			if uint32(numeric) == index {
				return index, nil
			}
		} else if iface, err := net.InterfaceByName(zone); err == nil && uint32(iface.Index) == index {
			return index, nil
		}
		return 0, fmt.Errorf("pinned UDP destination scope %q differs from interface %d: %w", zone, index, windows.WSAENETUNREACH)
	}
	if dst.IsLinkLocalUnicast() || dst.IsLinkLocalMulticast() || dst.IsInterfaceLocalMulticast() {
		return index, nil
	}
	return 0, nil
}

func pinnedRouteMatches(rows []ipForwardRow, dst netip.Addr, family uint16, index uint32) bool {
	longest, selected := -1, -1
	for _, row := range rows {
		if row.prefix.Family != family {
			continue
		}
		var ip netip.Addr
		if family == windows.AF_INET {
			ip = netip.AddrFrom4((*windows.RawSockaddrInet4)(unsafe.Pointer(&row.prefix)).Addr)
		} else {
			ip = netip.AddrFrom16(row.prefix.Addr)
		}
		bits := int(row.prefixBits)
		if !netip.PrefixFrom(ip, bits).Contains(dst) {
			continue
		}
		longest = max(longest, bits)
		if row.index == index {
			selected = max(selected, bits)
		}
	}
	return selected >= 0 && selected == longest
}
