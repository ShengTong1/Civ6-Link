package netx

import (
	"sort"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// ListSessionAdapters 枚举所有可用于联机会话的网卡（含虚拟网卡，标记后由 UI 折叠）。
// 与旧 ListAdapters 不同：包含 GUID/ifIndex/LUID/metric、带前缀与 scope 的地址、
// DAD 状态和虚拟卡标记；排除环回与未就绪地址，但保留链路本地 IPv6（带 scope）。
func ListSessionAdapters() ([]SessionAdapter, error) {
	list, buf, err := getAdapters()
	if err != nil {
		return nil, err
	}
	defer func() { _ = buf }()
	var out []SessionAdapter
	for _, a := range list {
		if a.IfType == windows.IF_TYPE_SOFTWARE_LOOPBACK {
			continue
		}
		name := windows.UTF16PtrToString(a.FriendlyName)
		desc := windows.UTF16PtrToString(a.Description)
		sa := SessionAdapter{
			ID:       guidString(a.AdapterName),
			Name:     name,
			Desc:     desc,
			IfType:   a.IfType,
			Up:       a.OperStatus == windows.IfOperStatusUp,
			LUID:     a.Luid,
			IfIndex4: a.IfIndex,
			IfIndex6: a.Ipv6IfIndex,
			Metric4:  a.Ipv4Metric,
			Metric6:  a.Ipv6Metric,
		}
		sa.Virtual, sa.VirtualName = detectVLAN(name, desc)
		if !sa.Virtual && isIgnoredAdapter(name, desc) {
			sa.Virtual = true
			sa.VirtualName = "虚拟/内部网卡"
		}
		for u := a.FirstUnicastAddress; u != nil; u = u.Next {
			ap, ok := sockaddrToAddr(&u.Address)
			if !ok || ap.IsUnspecified() || ap.IsMulticast() {
				continue
			}
			addr := SessionAddr{
				Addr:       ap.Unmap().WithZone(""),
				PrefixLen:  int(u.OnLinkPrefixLength),
				DADState:   int(u.DadState),
				DADOK:      usableDADState(u.DadState),
				PrefixOrig: int(u.PrefixOrigin),
				SuffixOrig: int(u.SuffixOrigin),
				// Windows 的 SkipAsSource 位于地址项 Flags；手动指定时 IP_ADAPTER_UNICAST_ADDRESS 会带该位。
				SkipAsSource: u.Flags&IPv6FlagSkipAsSource != 0,
				ValidFor:     u.ValidLifetime,
				PreferredFor: u.PreferredLifetime,
			}
			if ap.Is6() {
				addr.Temporary = u.SuffixOrigin == ipSuffixOriginRandom
				addr.LinkLocal = ap.IsLinkLocalUnicast()
				if addr.LinkLocal {
					addr.ScopeID = a.Ipv6IfIndex
				}
			}
			addr.Loopback = ap.IsLoopback()
			sa.Addrs = append(sa.Addrs, addr)
		}
		out = append(out, sa)
	}
	// 排序：UP 优先、有网关优先、metric 小优先、名称稳定。
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Up != out[j].Up {
			return out[i].Up
		}
		if out[i].HasGWv4 != out[j].HasGWv4 {
			return out[i].HasGWv4
		}
		if out[i].Metric4 != out[j].Metric4 {
			return out[i].Metric4 < out[j].Metric4
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

// guidString 把 AdapterName（形如 "{GUID}" 的 ANSI 字符串）规范化为大写花括号 GUID。
func guidString(p *byte) string {
	if p == nil {
		return ""
	}
	s := ""
	for i := 0; i < 64; i++ {
		c := *(*byte)(unsafe.Pointer(uintptr(unsafe.Pointer(p)) + uintptr(i)))
		if c == 0 {
			break
		}
		s += string(rune(c))
	}
	return strings.ToUpper(strings.TrimSpace(s))
}

// IP_DAD_STATE constant missing from the vendored Windows bindings.
const ipDadStatePreferred = 4

func usableDADState(state int32) bool { return state == ipDadStatePreferred }
