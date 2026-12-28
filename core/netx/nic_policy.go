package netx

import (
	"errors"
	"fmt"
	"net/netip"
	"sort"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// NIC 选择模式。默认 auto 与既有行为完全兼容：不施加任何接口约束。
const (
	NICModeAuto   = "auto"
	NICModePinned = "pinned"
)

// 网卡类型线索（与 GetAdaptersAddresses 的 IfType 对齐，仅用于 UI 折叠/提示）。
const (
	IfTypeOther      = 1
	IfTypeEthernet   = 6
	IfTypePpp        = 23
	IfTypeLoopback   = 24
	IfTypeTunnel     = 131
	IfTypeIeee80211  = 71
	IfTypeWwanPP     = 243
	IfTypeWwanMobile = 244
)

// SessionAddr 是某网卡上的一个单播地址，带前缀、作用域与 DAD 状态。
type SessionAddr struct {
	Addr       netip.Addr // 已去除 zone；IPv6 链路本地地址的 zone 由 ScopeID 表达
	PrefixLen  int        // 前缀长度
	ScopeID    uint32     // IPv6 scope id（链路本地时为 ifIndex），IPv4 为 0
	DADState   int        // 0 有效，1 优先，2 弃用，3 重复等（Windows IP_DAD_STATE）
	DADOK      bool       // 地址已通过 DAD，可用于绑定
	Temporary  bool       // IPv6 临时（隐私）地址
	LinkLocal  bool       // 链路本地地址
	Loopback   bool
	PrefixOrig int // PrefixOrigin
	SuffixOrig int // SuffixOrigin
}

// SessionAdapter 是一张可用于联机会话的网卡及其地址集合。
// ID 使用接口 GUID 的规范字符串（稳定，跨重启/重插不变），运行时索引仅用于日志与绑定。
type SessionAdapter struct {
	ID          string // 接口 GUID 规范字符串（稳定标识）
	Name        string // 友好名（如 "以太网"）
	Desc        string // 描述
	IfType      uint32
	Up          bool
	LUID        uint64
	IfIndex4    uint32
	IfIndex6    uint32
	Metric4     uint32
	Metric6     uint32
	HasGWv4     bool
	HasGWv6     bool
	Virtual     bool   // 虚拟网卡（VPN/虚拟局域网/Hyper-V 等）
	VirtualName string // 识别出的虚拟网卡软件名
	Addrs       []SessionAddr
}

// HasUsable reports whether the adapter is up and has at least one DAD-ready
// non-loopback unicast address.
func (a *SessionAdapter) HasUsable() bool {
	if !a.Up {
		return false
	}
	for _, s := range a.Addrs {
		if s.DADOK && !s.Loopback {
			return true
		}
	}
	return false
}

// PrimaryAddr returns the first DAD-ready address of the requested family
// (4 or 6), preferring stable (non-temporary) addresses. Returns ok=false when
// none is available.
func (a *SessionAdapter) PrimaryAddr(family int) (netip.Addr, bool) {
	var temp netip.Addr
	var haveTemp bool
	for _, s := range a.Addrs {
		if !s.DADOK || s.Loopback {
			continue
		}
		if family == 4 && !s.Addr.Is4() {
			continue
		}
		if family == 6 && !s.Addr.Is6() {
			continue
		}
		if s.Temporary {
			if !haveTemp {
				temp, haveTemp = s.Addr, true
			}
			continue
		}
		return s.Addr, true
	}
	if haveTemp {
		return temp, true
	}
	return netip.Addr{}, false
}

// findAddr returns the SessionAddr matching ap (family+bytes) if present.
func (a *SessionAdapter) findAddr(ap netip.Addr) (SessionAddr, bool) {
	ap = ap.Unmap().WithZone("")
	for _, s := range a.Addrs {
		if s.Addr.Unmap() == ap {
			return s, true
		}
	}
	return SessionAddr{}, false
}

// NICSelection 是用户对网卡的显式选择。Mode 为空等价于 auto。
// AdapterID 为接口 GUID 字符串；IPv4/IPv6 为空表示在该卡上自动选择首选有效源地址，
// 显式填写则必须存在于该卡上，否则报错（严格固定，不静默回退）。
type NICSelection struct {
	Mode      string // auto | pinned
	AdapterID string // 接口 GUID（pinned 时必填）
	IPv4      string // 可选：显式 IPv4 源地址
	IPv6      string // 可选：显式 IPv6 源地址（可带 %zone）
}

// IsAuto reports whether the selection means "system default" (no constraint).
func (s NICSelection) IsAuto() bool {
	return s.Mode == "" || s.Mode == NICModeAuto
}

// ResolvedNIC 是把 NICSelection 解析到具体运行时索引与地址后的结果。
type ResolvedNIC struct {
	Mode       string
	AdapterID  string
	Adapter    SessionAdapter // 解析后的网卡快照
	IfIndex4   uint32         // IPv4 接口索引（IP_UNICAST_IF 用网络字节序，见方法）
	IfIndex6   uint32         // IPv6 接口索引（IPV6_UNICAST_IF 用主机字节序）
	IPv4       netip.Addr     // 选定 IPv4 源地址（可能为空）
	IPv4Prefix int
	IPv6       netip.Addr // 选定 IPv6 源地址（可能为空）
	IPv6Prefix int
	ScopeID    uint32 // IPv6 链路本地 scope（= IfIndex6）；非链路本地为 0
}

// HasIPv4 / HasIPv6 报告解析结果是否含该族地址。
func (r *ResolvedNIC) HasIPv4() bool { return r.IPv4.IsValid() }
func (r *ResolvedNIC) HasIPv6() bool { return r.IPv6.IsValid() }

// IPv4IfIndexNetworkOrder returns the IP_UNICAST_IF value in network byte order,
// as required by the Winsock option.
func (r *ResolvedNIC) IPv4IfIndexNetworkOrder() uint32 {
	b := r.IfIndex4
	return (b&0xFF)<<24 | (b&0xFF00)<<8 | (b>>8)&0xFF00 | (b>>24)&0xFF
}

// errNIC 用于包装网卡解析错误，便于上层区分"固定失败"与其它错误。
var ErrNICNotFound = errors.New("未找到所选网卡（可能已拔出、禁用或重装，请重新选择）")
var ErrNICStaleAddr = errors.New("所选网卡上不存在该地址（地址可能已变化，请刷新后重选）")
var ErrNICDown = errors.New("所选网卡未启用或没有可用地址")

// ResolveNIC 把选择解析为运行时索引与地址。auto 模式返回 nil（表示不施加约束）。
// pinned 模式严格：网卡不存在、未启用、显式地址缺失、地址族不符都返回错误，绝不回退。
func ResolveNIC(sel NICSelection) (*ResolvedNIC, error) {
	if sel.IsAuto() {
		return nil, nil
	}
	if sel.Mode != NICModePinned {
		return nil, fmt.Errorf("未知的网卡选择模式 %q", sel.Mode)
	}
	if strings.TrimSpace(sel.AdapterID) == "" {
		return nil, errors.New("固定网卡模式必须指定网卡")
	}
	adapters, err := ListSessionAdapters()
	if err != nil {
		return nil, fmt.Errorf("枚举网卡失败：%w", err)
	}
	return resolveNICFrom(adapters, sel)
}

// resolveNICFrom 是 ResolveNIC 的纯逻辑核心，便于单元测试注入网卡快照。
func resolveNICFrom(adapters []SessionAdapter, sel NICSelection) (*ResolvedNIC, error) {
	if sel.IsAuto() {
		return nil, nil
	}
	if sel.Mode != NICModePinned {
		return nil, fmt.Errorf("未知的网卡选择模式 %q", sel.Mode)
	}
	var adapter *SessionAdapter
	for i := range adapters {
		if strings.EqualFold(adapters[i].ID, sel.AdapterID) {
			adapter = &adapters[i]
			break
		}
	}
	if adapter == nil {
		return nil, fmt.Errorf("%w：%s", ErrNICNotFound, sel.AdapterID)
	}
	if !adapter.Up {
		return nil, fmt.Errorf("%w：%s 未启用", ErrNICDown, adapter.Name)
	}
	r := &ResolvedNIC{
		Mode:      NICModePinned,
		AdapterID: adapter.ID,
		Adapter:   *adapter,
		IfIndex4:  adapter.IfIndex4,
		IfIndex6:  adapter.IfIndex6,
	}

	// IPv4
	if strings.TrimSpace(sel.IPv4) != "" {
		ap, perr := netip.ParseAddr(strings.TrimSpace(sel.IPv4))
		if perr != nil || !ap.Is4() {
			return nil, fmt.Errorf("%w：IPv4 地址 %q 无效", ErrNICStaleAddr, sel.IPv4)
		}
		sa, ok := adapter.findAddr(ap)
		if !ok || !sa.DADOK {
			return nil, fmt.Errorf("%w：%s 上无 %s", ErrNICStaleAddr, adapter.Name, ap)
		}
		r.IPv4, r.IPv4Prefix = ap.Unmap(), sa.PrefixLen
	} else if ap, ok := adapter.PrimaryAddr(4); ok {
		sa, _ := adapter.findAddr(ap)
		r.IPv4, r.IPv4Prefix = ap, sa.PrefixLen
	}

	// IPv6
	if strings.TrimSpace(sel.IPv6) != "" {
		ap, perr := netip.ParseAddr(strings.TrimSpace(sel.IPv6))
		if perr != nil || !ap.Is6() || ap.Is4In6() {
			return nil, fmt.Errorf("%w：IPv6 地址 %q 无效", ErrNICStaleAddr, sel.IPv6)
		}
		base := ap.WithZone("")
		sa, ok := adapter.findAddr(base)
		if !ok || !sa.DADOK {
			return nil, fmt.Errorf("%w：%s 上无 %s", ErrNICStaleAddr, adapter.Name, base)
		}
		r.IPv6, r.IPv6Prefix = base, sa.PrefixLen
		if base.IsLinkLocalUnicast() {
			// 链路本地地址的 scope 必须由本机 ifIndex 补齐，绝不能沿用对端数字。
			zone := ap.Zone()
			if zone != "" {
				// 显式 zone 只接受本机 ifIndex 或网卡名匹配；否则以本机 ifIndex 为准。
				if !zoneMatchesAdapter(zone, *adapter) {
					return nil, fmt.Errorf("%w：IPv6 scope %q 与本机网卡不符", ErrNICStaleAddr, zone)
				}
			}
			r.ScopeID = adapter.IfIndex6
		}
	} else if ap, ok := adapter.PrimaryAddr(6); ok {
		sa, _ := adapter.findAddr(ap)
		r.IPv6, r.IPv6Prefix = ap, sa.PrefixLen
		if ap.IsLinkLocalUnicast() {
			r.ScopeID = adapter.IfIndex6
		}
	}

	if !r.HasIPv4() && !r.HasIPv6() {
		return nil, fmt.Errorf("%w：%s 没有可用地址", ErrNICDown, adapter.Name)
	}
	return r, nil
}

// zoneMatchesAdapter reports whether an IPv6 zone string refers to this adapter,
// either as the numeric ifIndex or the friendly name.
func zoneMatchesAdapter(zone string, a SessionAdapter) bool {
	if zone == "" {
		return true
	}
	if strings.EqualFold(zone, a.Name) {
		return true
	}
	var n uint64
	if _, err := fmt.Sscanf(zone, "%d", &n); err == nil {
		return uint32(n) == a.IfIndex6 || uint32(n) == a.IfIndex4
	}
	return false
}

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
			if !ok {
				continue
			}
			addr := SessionAddr{
				Addr:       ap.Unmap().WithZone(""),
				PrefixLen:  int(u.OnLinkPrefixLength),
				DADState:   int(u.DadState),
				DADOK:      u.DadState != ipDadStateDeprecated && u.DadState != 3, // 3=Duplicate
				PrefixOrig: int(u.PrefixOrigin),
				SuffixOrig: int(u.SuffixOrigin),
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

// FindSessionAdapterByID 返回指定 GUID 的网卡快照（用于 UI 展示与重解析）。
func FindSessionAdapterByID(id string) (*SessionAdapter, error) {
	adapters, err := ListSessionAdapters()
	if err != nil {
		return nil, err
	}
	for i := range adapters {
		if strings.EqualFold(adapters[i].ID, id) {
			return &adapters[i], nil
		}
	}
	return nil, fmt.Errorf("%w：%s", ErrNICNotFound, id)
}
