package netx

import (
	"errors"
	"fmt"
	"net/netip"
	"strings"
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
	PrefixOrig int    // PrefixOrigin：0 Other、1 Manual、2 WellKnown、3 Dhcp、4 RouterAdvertisement
	SuffixOrig int    // SuffixOrigin：0 Other、1 Manual、2 WellKnown、3 Dhcp、4 LinkLayer、5 Random
	SkipAsSource bool // 地址项 Flags 0x8000：不作默认源地址，依赖默认路由的出站不会选它
	ValidFor     uint32 // ValidLifetime 剩余秒数（0 未知或已用尽；0xFFFFFFFF 无限）
	PreferredFor uint32 // PreferredLifetime 剩余秒数（0 未知；0xFFFFFFFF 无限）
}

// IP_ADAPTER_UNICAST_ADDRESS.Flags 的 SkipAsSource 位。
const IPv6FlagSkipAsSource = 0x8000

// IP_PREFIX_ORIGIN / IP_SUFFIX_ORIGIN 常量（与 iphlpapi.h 一致）。
const (
	PrefixOriginOther               = 0
	PrefixOriginManual              = 1
	PrefixOriginWellKnown           = 2
	PrefixOriginDhcp                = 3
	PrefixOriginRouterAdvertisement = 4
	SuffixOriginOther               = 0
	SuffixOriginManual              = 1
	SuffixOriginWellKnown           = 2
	SuffixOriginDhcp                = 3
	SuffixOriginLinkLayer           = 4
	SuffixOriginRandom              = 5
)

// 地址寿命阈值：剩余寿命不足以覆盖一次长时间联机的地址不参与自动推荐。
// 临时（隐私）地址寿命常为数小时到一天，低于该阈值；稳定地址通常为 dhcp 租期或无限。
const (
	ipv6MinValidLifetime     = 2 * 60 * 60  // 剩有效寿命不足 2 小时的 IPv6 不推荐
	ipv6ShortLifetimeSeconds = 12 * 60 * 60 // 低于 12 小时给出寿命提示
)

// IPv6 线路类别：数值越小越优先。自动推荐顺序：
// 可用 DHCP > 明确静态 > 稳定 SLAAC > 其它全球来源 > 临时（Random 兜底展示）> ULA；
// 链路本地不参与自动推荐，但在单独判定同路由器直连时使用。
const (
	IPv6LineNone     = 0
	IPv6LineDHCP     = 1
	IPv6LineStatic   = 2
	IPv6LineSLAAC    = 3
	IPv6LineOther    = 4
	IPv6LineTemp     = 5
	IPv6LineULA      = 6
	IPv6LineLinkOnly = 7
)

func isULA(ip netip.Addr) bool {
	if !ip.Is6() {
		return false
	}
	b := ip.As16()
	return b[0]&0xfe == 0xfc
}

// IPv6AddrClass 是一次 IPv6 地址分类结果（供推荐排序与 UI 提示共用）。
type IPv6AddrClass struct {
	Range      int    // IPv6Line*
	LinkLocal  bool   // 链路本地地址
	ULA        bool   // 唯一本地（fc00::/7）
	Temporary  bool   // 临时（隐私）地址
	SkipSource bool   // 不参与自动推荐（SkipAsSource 或寿命不足）
	ShortLife  bool   // 寿命偏短（提示用）
	Lifetime   uint32 // 生效的剩余寿命秒数（0 未知）
}

// ClassifyIPv6 依据前缀/后缀来源、临时标记与寿命给出推荐分类。
func ClassifyIPv6(s SessionAddr) IPv6AddrClass {
	ip := s.Addr
	c := IPv6AddrClass{}
	c.Temporary = s.Temporary
	c.LinkLocal = s.LinkLocal || ip.IsLinkLocalUnicast()
	c.ULA = isULA(ip)
	if c.LinkLocal {
		c.Range = IPv6LineLinkOnly
		return c
	}
	if c.ULA {
		c.Range = IPv6LineULA
	} else {
		switch {
		case s.PrefixOrig == PrefixOriginDhcp || s.SuffixOrig == SuffixOriginDhcp:
			c.Range = IPv6LineDHCP
		case s.PrefixOrig == PrefixOriginManual:
			c.Range = IPv6LineStatic
		case s.PrefixOrig == PrefixOriginRouterAdvertisement || s.SuffixOrig == SuffixOriginLinkLayer:
			c.Range = IPv6LineSLAAC
		default:
			c.Range = IPv6LineOther
		}
	}
	if c.Temporary {
		c.Range = IPv6LineTemp
	} else if s.SkipAsSource {
		c.SkipSource = true
	}
	life := s.ValidFor
	if life == 0 {
		life = s.PreferredFor
	}
	c.Lifetime = life
	if life != 0 && life != ^uint32(0) {
		if life < ipv6MinValidLifetime {
			c.ShortLife = true
			c.SkipSource = true
		} else if life < ipv6ShortLifetimeSeconds {
			c.ShortLife = true
		}
	}
	// PreferredLifetime 为 0 而还有有效寿命：Windows 语义为“已弃用”（不再作首选源），
	// 仅当调用方显式给出寿命字段时才可据此判断（ValidFor>0 或该地址已带来源）。
	if s.PreferredFor == 0 && s.ValidFor > 0 && c.Range != IPv6LineLinkOnly {
		c.ShortLife = true
		if !c.ULA {
			c.SkipSource = true
		}
	}
	if s.PreferredFor != 0 && s.PreferredFor != ^uint32(0) && s.PreferredFor < ipv6MinValidLifetime {
		c.ShortLife = true
	}
	return c
}

// ipv6AutoScore 返回自动推荐分（越小越优先）。链路本地、SkipAsSource 或寿命不足的
// 稳定地址不参与自动推荐；
// 档位：0 可用 DHCP/静态，1 稳定 SLAAC/其它，2 ULA，3 临时。
func ipv6AutoScore(s SessionAddr) (int, bool) {
	c := ClassifyIPv6(s)
	if c.LinkLocal {
		return 0, false
	}
	if c.SkipSource && !c.Temporary && !c.ULA {
		return 0, false
	}
	rank := 0
	switch c.Range {
	case IPv6LineDHCP:
		rank = 0
	case IPv6LineStatic:
		rank = 5
	case IPv6LineSLAAC:
		rank = 10
	case IPv6LineOther:
		rank = 11
	case IPv6LineTemp:
		rank = 20
	case IPv6LineULA:
		rank = 30
	default:
		return 0, false
	}
	return rank, true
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

// autoEntry 记录自动择优的当前最佳地址；单独成结构体便于在循环中只做一次
// 简单比较（score 小者优先，同分取数值较小的地址）。
type autoEntry struct {
	valid bool
	score int
	addr  netip.Addr
}

func (e autoEntry) better(score int, ip netip.Addr) bool {
	if !e.valid {
		return true
	}
	if score != e.score {
		return score < e.score
	}
	return ip.Less(e.addr)
}

// PrimaryAddr discards unusable addresses before comparing scope and stability.
// IPv6 推荐顺序见 ipv6AutoScore（同卡 DHCP > 明确静态 > 稳定 SLAAC > 临时兜底 > ULA；
// SkipAsSource 与寿命不足的稳定地址不参与自动推荐，但可被显式选择使用）；同档内按 IP 数值稳定排序。
func (a *SessionAdapter) PrimaryAddr(family int) (netip.Addr, bool) {
	var pick autoEntry
	for i := 0; i < len(a.Addrs); i++ {
		s := &a.Addrs[i]
		ip := s.Addr
		if !s.DADOK || s.Loopback || ip.Is4In6() || ip.IsLoopback() || !(ip.IsGlobalUnicast() || ip.IsLinkLocalUnicast()) {
			continue
		}
		if !(family == 4 && ip.Is4() || family == 6 && ip.Is6()) {
			continue
		}
		var rank int
		if family == 6 {
			var ok bool
			rank, ok = ipv6AutoScore(*s)
			if !ok {
				continue
			}
		} else {
			rank = 4
			if ip.IsLinkLocalUnicast() {
				rank = 0
			} else if ip.IsPrivate() {
				rank = 2
			}
			if !s.Temporary {
				rank++
			}
		}
		if pick.better(rank, ip) {
			pick = autoEntry{valid: true, score: rank, addr: ip}
		}
	}
	return pick.addr, pick.valid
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
	IPv6Class  IPv6AddrClass // 选定 IPv6 的分类（范围/寿命提示用）
	ScopeID    uint32        // IPv6 链路本地 scope（= IfIndex6）；非链路本地为 0
}

// IPv6Hint 返回所选 IPv6 的提示文本（临时地址/ULA/寿命偏短/SkipAsSource），
// 首选地址无提示时返回空字符串。
func (r *ResolvedNIC) IPv6Hint() string {
	if r == nil || !r.HasIPv6() {
		return ""
	}
	return IPv6ClassHint(r.IPv6, r.IPv6Class)
}

// IPv6ClassHint 给出分类提示，供 IPv6 页的连接说明与结果提示使用。
func IPv6ClassHint(ip netip.Addr, c IPv6AddrClass) string {
	var parts []string
	if c.ULA {
		parts = append(parts, "唯一本地地址（fc00::/7），仅同一虚拟局域网/内网可达")
	} else if c.Temporary {
		parts = append(parts, "临时（隐私）地址，会被系统定期更换，仅供短期使用")
	}
	if c.ShortLife {
		if l := LifeTextFor(c.Lifetime); l != "" {
			parts = append(parts, "剩余寿命约 "+l)
		}
	}
	if c.SkipSource {
		parts = append(parts, "系统不优先将此地址作为源地址（SkipAsSource 或寿命不足）")
	}
	return strings.Join(parts, "；")
}

// LifeTextFor 把剩余秒数格式化为中文时长（0/未知返回空，0xFFFFFFFF 返回“无限”）。
func LifeTextFor(sec uint32) string {
	if sec == 0 {
		return ""
	}
	if sec == ^uint32(0) {
		return "无限"
	}
	if sec < 3600 {
		return fmt.Sprintf("%d 分钟", (sec+59)/60)
	}
	if sec < 24*3600 {
		return fmt.Sprintf("%d 小时", sec/3600)
	}
	return fmt.Sprintf("%d 天", sec/(24*3600))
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
		r.IPv6Class = ClassifyIPv6(sa)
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
		r.IPv6Class = ClassifyIPv6(sa)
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
