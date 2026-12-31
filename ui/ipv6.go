package ui

import (
	"civlink/core/inject"
	"civlink/core/netx"
	"errors"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/lxn/walk"
)

// The IPv6 tab is a direct-connect mode, peer to the LAN tab: the host and the
// guest talk straight over IPv6 (or an ICV6 share code) without the cloud relay.
// The game's own session socket stays IPv4; the injciv6 hook carries the session
// on an IPv6 companion socket, so a pinned adapter may be dual-stack or IPv6-only.

type ipv6Adapter struct {
	netx.SessionAdapter
	ip netip.Addr
}

func (n ipv6Adapter) hasMetric() bool {
	return n.IfIndex6 != 0 && n.Metric6 != 0 && n.Metric6 != ^uint32(0)
}

func (n ipv6Adapter) temporary() bool {
	for _, addr := range n.Addrs {
		if addr.Addr == n.ip {
			return addr.Temporary
		}
	}
	return false
}

// ipv6ClassOf 返回所选地址的分类（来源/范围/寿命）。地址不在快照中时退化为仅按
// 字面量（链路本地/ULA/临时标记）判断。
func (n ipv6Adapter) classOf(ip netip.Addr) netx.IPv6AddrClass {
	for _, addr := range n.Addrs {
		if addr.Addr.Unmap().WithZone("") == ip.Unmap().WithZone("") {
			return netx.ClassifyIPv6(addr)
		}
	}
	return netx.ClassifyIPv6(netx.SessionAddr{Addr: ip, LinkLocal: isLinkLocal(ip), DADOK: true})
}

// tier 作为跨网卡排序的第一关键字：线路来源类别（DHCP > 静态 > SLAAC > 临时 > ULA），
// 与 netx 的 IPv6Line* 同序；临时地址排在 ULA 之前（只有临时全球地址时也兜底展示）。
func (n ipv6Adapter) tier() int { return n.classOf(n.ip).Range }

func (n ipv6Adapter) hint() string { return netx.IPv6ClassHint(n.ip, n.classOf(n.ip)) }

func (n ipv6Adapter) cells() [3]string {
	metric := "未知"
	if n.hasMetric() {
		metric = strconv.FormatUint(uint64(n.Metric6), 10)
	}
	return [3]string{n.Name, n.ip.String(), metric}
}

type ipv6NICRow struct {
	selection nicSelection
	cells     [3]string
}

// ipv6NICPanel is the IPv6 tab's adapter table, mirroring lanNICPanel.
type ipv6NICPanel struct {
	table         *walk.TableView
	model         ipv6NICTable
	note, caption *walk.Label
	copy          *walk.PushButton

	refreshed time.Time
	filling   bool
	loadErr   error
	address   string
}

type ipv6NICTable struct {
	lanNICTable
	rows []ipv6NICRow
}

func (m *ipv6NICTable) RowCount() int             { return len(m.rows) }
func (m *ipv6NICTable) Value(row, column int) any { return m.rows[row].cells[column] }

func autoIPv6NICRow() ipv6NICRow {
	return ipv6NICRow{cells: [3]string{"自动选择"}}
}

// ipv6AdapterChoices selects adapters that can carry an IPv6 direct session:
// up, with a DAD-ready global-unicast IPv6 address. Dual-stack and IPv6-only
// adapters are both eligible; the automatic pick prefers a routable global IPv6.
func ipv6AdapterChoices(adapters []netx.SessionAdapter) (options []ipv6Adapter, automatic ipv6Adapter) {
	for _, adapter := range adapters {
		ip, ok := adapter.PrimaryAddr(6)
		if adapter.ID != "" && adapter.Up && ok && ip.Is6() && !ip.Is4In6() && ip.IsGlobalUnicast() {
			options = append(options, ipv6Adapter{adapter, ip})
		}
	}
	sort.SliceStable(options, func(i, j int) bool {
		left, right := options[i], options[j]
		// 先按线路类别（DHCP > 静态 > SLAAC > 临时 > ULA），再按公网/私网、metric、名称。
		if lt, rt := left.tier(), right.tier(); lt != rt {
			return lt < rt
		}
		if left.ip.IsPrivate() != right.ip.IsPrivate() {
			return !left.ip.IsPrivate()
		}
		if left.temporary() != right.temporary() {
			return !left.temporary()
		}
		if left.hasMetric() != right.hasMetric() {
			return left.hasMetric()
		}
		if left.hasMetric() && left.Metric6 != right.Metric6 {
			return left.Metric6 < right.Metric6
		}
		return left.Name < right.Name
	})
	for _, adapter := range options {
		if !isLinkLocal(adapter.ip) {
			return options, adapter
		}
	}
	return options, automatic
}

func isLinkLocal(ip netip.Addr) bool { return ip.Is6() && ip.IsLinkLocalUnicast() }

// ipv6HostAddress is the address the host shares with guests.
func ipv6HostAddress(ip netip.Addr) string {
	if !ip.IsValid() {
		return ""
	}
	return ip.WithZone("").String()
}

// formatIPv6Endpoint renders an address:port with the address bracketed, as the
// guest input and the copy action expect.
func formatIPv6Endpoint(ip netip.Addr, port int) string {
	if port <= 0 {
		port = netx.GamePort
	}
	return netip.AddrPortFrom(ip.WithZone(""), uint16(port)).String()
}

// parseIPv6HostInput parses what a guest pastes into the IPv6 tab: a bare IPv6
// address, [addr], [addr]:port, addr:port, or an ICV6 share code inside a longer
// invitation. It rejects IPv4 targets and non-IPv6 input with a clear message,
// because this tab only connects over IPv6.
func parseIPv6HostInput(raw string) (*netx.HostInput, error) {
	input, err := netx.ParseHostInput(raw)
	if err != nil {
		return nil, err
	}
	if input.Kind == netx.KindDomain {
		return nil, errors.New("IPv6 直连请填写房主的 IPv6 地址或邀请码，不支持域名")
	}
	if !input.IsIPv6() {
		return nil, errors.New("这是 IPv4 地址，IPv6 直连页只接受 IPv6 地址或邀请码；局域网联机请用「局域网」页")
	}
	return input, nil
}

// validateIPv6Guest checks the guest's pasted host address and the selected
// adapter before starting. Every failure branch returns a user-facing error so
// the UI never fails silently.
func validateIPv6Guest(sel nicSelection, raw string) (*netx.HostInput, *netx.ResolvedNIC, error) {
	input, err := parseIPv6HostInput(raw)
	if err != nil {
		return nil, nil, err
	}
	resolved, err := resolveNICSelection(sel)
	if err != nil {
		return nil, nil, &playIssue{"所选网卡不可用，请在 IPv6 页重新选择。", err}
	}
	if resolved != nil {
		if !resolved.HasIPv6() {
			return nil, nil, errors.New("所选网卡没有可用的 IPv6 地址，无法进行 IPv6 直连；请更换网卡或改用局域网/云中继。")
		}
		if isLinkLocal(resolved.IPv6) {
			return nil, nil, errors.New("所选网卡的 IPv6 是链路本地地址（fe80 开头），只能连同一路由器下的设备；请换用有公网 IPv6 的网卡。")
		}
	}
	return input, resolved, nil
}

// validateIPv6Host checks the host's selected adapter before starting.
func validateIPv6Host(sel nicSelection) (*netx.ResolvedNIC, error) {
	resolved, err := resolveNICSelection(sel)
	if err != nil {
		return nil, &playIssue{"所选网卡不可用，请在 IPv6 页重新选择。", err}
	}
	if resolved != nil {
		if !resolved.HasIPv6() {
			return nil, errors.New("所选网卡没有可用的 IPv6 地址，无法作为 IPv6 直连房主；请更换网卡或改用局域网/云中继。")
		}
		if isLinkLocal(resolved.IPv6) {
			return nil, errors.New("所选网卡的 IPv6 是链路本地地址（fe80 开头），无法作为公网 IPv6 直连房主；请换用有公网 IPv6 的网卡。")
		}
	}
	return resolved, nil
}

// buildIPv6DirectConfig builds the inject config for an IPv6 direct session.
// mode=ipv6 makes the hook resolve the host over IPv6 only; the NIC policy is
// applied by the caller from the resolved selection.
func buildIPv6DirectConfig(host bool, hostAddress string, port int, resolved *netx.ResolvedNIC) (inject.Config, error) {
	cfg := inject.DefaultConfig()
	cfg.Mode = "ipv6"
	if host {
		cfg.Role = "host"
	} else {
		cfg.Role = "client"
		if hostAddress == "" {
			return cfg, errors.New("请填写房主的 IPv6 地址或邀请码。")
		}
		cfg.HostAddress = hostAddress
		if port > 0 {
			cfg.HostPort = uint16(port)
		}
	}
	if resolved != nil {
		cfg.NICPolicy = netx.NICModePinned
		cfg.NICAdapterID = resolved.AdapterID
		if resolved.HasIPv6() {
			cfg.NICIPv6 = resolved.IPv6.WithZone("").String()
		}
	}
	return cfg, cfg.Validate()
}

// addressHint prefixes an explicit-address hint with its context so the note
// is understandable without the table row. Empty hints stay empty.
func addressHint(hint string) string {
	if hint == "" {
		return ""
	}
	return "所选地址：" + hint
}

// ipv6ErrorText maps a start failure to a clear, actionable message for the
// IPv6 tab. It keeps the underlying cause for the details dialog.
func ipv6ErrorText(err error) string {
	if err == nil {
		return ""
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "ipv6") && strings.Contains(msg, "网卡"):
		return "所选网卡没有可用的 IPv6 地址。"
	case strings.Contains(msg, "链路本地") || strings.Contains(msg, "fe80"):
		return "IPv6 地址是链路本地地址，只能连同一路由器下的设备。"
	case strings.Contains(msg, "no route") || strings.Contains(msg, "unreachable") || strings.Contains(msg, "网络不可达"):
		return "本机没有到对方的 IPv6 路由，请确认双方都有公网 IPv6。"
	}
	return ""
}

// refreshIPv6NICOptions reloads the IPv6 adapter table. It mirrors the LAN flow
// (auto row first, restore the saved pin, keep the copy action slot) so both
// tabs share the same three-column layout and zero-shift behavior.
func (a *app) refreshIPv6NICOptions() {
	p := &a.nic6
	p.refreshed = time.Now()
	p.filling = true
	defer func() { p.filling = false }()
	current, loadErr := loadNICSelection(nicConfigPath())
	current.IPv4 = ""
	adapters, listErr := netx.ListSessionAdapters()
	options, automatic := ipv6AdapterChoices(adapters)
	p.loadErr, p.address = loadErr, ""
	hint := ""
	if automatic.ip.IsValid() {
		p.address = automatic.ip.String()
		hint = addressHint(automatic.hint())
	}
	rows := []ipv6NICRow{autoIPv6NICRow()}
	index := 0
	p.note.SetText("")
	for _, adapter := range options {
		choice := nicSelection{Mode: netx.NICModePinned, AdapterID: adapter.ID}
		if !current.IsAuto() && strings.EqualFold(current.AdapterID, adapter.ID) {
			index, choice = len(rows), current
			p.address = ""
			resolved, err := resolveNICSelection(current)
			if err == nil && resolved.HasIPv6() && resolved.IPv6.IsGlobalUnicast() {
				adapter.ip = resolved.IPv6
				p.address = adapter.ip.WithZone("").String()
				hint = addressHint(resolved.IPv6Hint())
			} else {
				adapter.ip = netip.Addr{}
				p.note.SetText("已保存的网卡没有可用 IPv6，请重新选择。")
			}
		}
		cells := adapter.cells()
		if !adapter.ip.IsValid() {
			cells[1] = ""
		}
		rows = append(rows, ipv6NICRow{selection: choice, cells: cells})
	}
	if !current.IsAuto() && index == 0 {
		index = len(rows)
		p.address = ""
		rows = append(rows, ipv6NICRow{selection: current, cells: [3]string{"原网卡已找不到"}})
	}
	switch {
	case loadErr != nil:
		index, p.address = -1, ""
		p.note.SetText("网卡配置无法使用，请重选或在设置中恢复自动。")
	case listErr != nil:
		p.note.SetText("无法读取网卡列表，请检查 Windows 网络设置。")
	case p.address == "" && p.note.Text() == "":
		p.note.SetText("找不到可分享的 IPv6，请连接 IPv6 网络或更换网卡。")
	}
	// 范围/寿命提示：临时地址、ULA、寿命偏短或 SkipAsSource 的地址给出明确说明；
	// 已有更严重的配置错误时以错误为准。
	if hint != "" && (p.note.Text() == "" || p.note.Text() == "已保存的网卡没有可用 IPv6，请重新选择。") {
		if p.address != "" {
			p.note.SetText(hint)
		} else {
			p.note.SetText(strings.TrimPrefix(hint, "所选地址："))
		}
	}
	p.note.SetVisible(p.note.Text() != "")
	changed := !rowsEqualIPv6(p.model.rows, rows)
	if changed {
		p.model.rows = rows
		p.model.PublishRowsReset()
	}
	if changed || p.table.CurrentIndex() != index {
		_ = p.table.SetCurrentIndex(index)
	}
	a.render()
}

func rowsEqualIPv6(a, b []ipv6NICRow) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].cells != b[i].cells || a[i].selection != b[i].selection {
			return false
		}
	}
	return true
}

// ipv6ExplicitAddresses lists the selectable IPv6 addresses on one adapter
// for explicit user choice: every DAD-ready global-unicast IPv6 (including
// temporary and ULA addresses, which carry a hint) ordered by the same
// recommendation tiers as automatic selection. Link-local addresses are
// excluded (they cannot carry a public direct session).
func ipv6ExplicitAddresses(adapter netx.SessionAdapter) []netx.SessionAddr {
	var out []netx.SessionAddr
	for _, addr := range adapter.Addrs {
		ip := addr.Addr.Unmap().WithZone("")
		if !addr.DADOK || addr.Loopback || !ip.Is6() || ip.Is4In6() || ip.IsLinkLocalUnicast() || !ip.IsGlobalUnicast() {
			continue
		}
		// 同一地址只列一次（大小写/zone/重复枚举）。
		dup := false
		for _, seen := range out {
			if seen.Addr.Unmap().WithZone("") == ip {
				dup = true
				break
			}
		}
		if !dup {
			out = append(out, addr)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		ci, cj := netx.ClassifyIPv6(out[i]), netx.ClassifyIPv6(out[j])
		if ci.Range != cj.Range {
			return ci.Range < cj.Range
		}
		if ci.SkipSource != cj.SkipSource {
			return !ci.SkipSource
		}
		return out[i].Addr.Unmap().WithZone("").Less(out[j].Addr.Unmap().WithZone(""))
	})
	return out
}

// ipv6ExplicitLabel formats one explicit-address choice for user-facing lists:
// the address plus its range/lifetime hint when it is not a preferred stable one.
func ipv6ExplicitLabel(addr netx.SessionAddr) string {
	ip := addr.Addr.Unmap().WithZone("")
	label := ip.String()
	if hint := netx.IPv6ClassHint(ip, netx.ClassifyIPv6(addr)); hint != "" {
		label += "（" + hint + "）"
	}
	return label
}

// selectIPv6Address builds the pinned selection for an explicitly chosen IPv6
// address on adapter. An empty address keeps the adapter's automatic pick.
func selectIPv6Address(adapterID, address string) nicSelection {
	address = strings.TrimSpace(address)
	return nicSelection{Mode: netx.NICModePinned, AdapterID: adapterID, IPv6: address}
}

func (a *app) chooseIPv6NIC() {
	p := &a.nic6
	if !a.ready || p.filling || !a.idle() || !a.usingIPv6() {
		return
	}
	index := p.table.CurrentIndex()
	if index < 0 || index >= p.model.RowCount() {
		return
	}
	sel := p.model.rows[index].selection
	if resolved, err := resolveNICSelection(sel); err != nil || (resolved != nil && !resolved.HasIPv6()) {
		a.refreshIPv6NICOptions()
		p.note.SetText("此网卡无可用 IPv6，请启用它或重新选择。")
		p.note.SetVisible(true)
		return
	}
	a.storeNIC(sel)
}
