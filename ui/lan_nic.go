package ui

import (
	"civlink/core/netx"
	"math"
	"net/netip"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/lxn/walk"
)

type lanNICPanel struct {
	table         *walk.TableView
	model         lanNICTable
	note, caption *walk.Label
	copy          *walk.PushButton

	refreshed time.Time
	filling   bool
	loadErr   error
	address   string
}

type lanAdapter struct {
	netx.SessionAdapter
	ip netip.Addr
}

// GetAdaptersAddresses supplies Metric4 for the IPv4 interface. An
// unreported/invalid metric must not be treated as the highest priority.
func (n lanAdapter) hasMetric() bool {
	return n.IfIndex4 != 0 && n.Metric4 != 0 && n.Metric4 != math.MaxUint32
}

type lanNICRow struct {
	selection nicSelection
	cells     [3]string
}

type lanNICTable struct {
	walk.TableModelBase
	rows []lanNICRow
}

func (m *lanNICTable) RowCount() int             { return len(m.rows) }
func (m *lanNICTable) Value(row, column int) any { return m.rows[row].cells[column] }

func (n lanAdapter) cells() [3]string {
	metric := "未知"
	if n.hasMetric() {
		metric = strconv.FormatUint(uint64(n.Metric4), 10)
	}
	return [3]string{n.Name, n.ip.String(), metric}
}

func autoNICRow() lanNICRow {
	return lanNICRow{cells: [3]string{"自动选择"}}
}
func lanAdapterChoices(adapters []netx.SessionAdapter) (options []lanAdapter, automatic lanAdapter) {
	for _, adapter := range adapters {
		ip, ok := adapter.PrimaryAddr(4)
		if adapter.ID != "" && adapter.Up && ok && ip.IsGlobalUnicast() {
			options = append(options, lanAdapter{adapter, ip})
		}
	}
	sort.SliceStable(options, func(i, j int) bool {
		left, right := options[i], options[j]
		if left.hasMetric() != right.hasMetric() {
			return left.hasMetric()
		}
		if left.hasMetric() && left.Metric4 != right.Metric4 {
			return left.Metric4 < right.Metric4
		}
		return left.Name < right.Name
	})
	for _, adapter := range options {
		kind, _, _ := netx.ClassifyIP(adapter.ip)
		if kind == netx.KindIPv4LAN || kind == netx.KindIPv4VLAN {
			return options, adapter
		}
	}
	return options, automatic
}

func (a *app) refreshIdleNIC() {
	p := &a.nic
	if a.idle() && !a.usingCloud() && p.table.Visible() &&
		time.Since(p.refreshed) >= 5*time.Second {
		a.refreshNICOptions()
	}
	q := &a.nic6
	if a.idle() && a.usingIPv6() && q.table.Visible() &&
		time.Since(q.refreshed) >= 5*time.Second {
		a.refreshIPv6NICOptions()
	}
}
func (a *app) refreshNICOptions() {
	p := &a.nic
	p.refreshed = time.Now()
	p.filling = true
	defer func() { p.filling = false }()
	current, loadErr := loadNICSelection(nicConfigPath())
	current.IPv6 = ""
	adapters, listErr := netx.ListSessionAdapters()
	options, automatic := lanAdapterChoices(adapters)
	p.loadErr, p.address = loadErr, ""
	if automatic.ip.IsValid() {
		p.address = automatic.ip.String()
	}
	rows := []lanNICRow{autoNICRow()}
	index := 0
	p.note.SetText("")
	for _, adapter := range options {
		choice := nicSelection{Mode: netx.NICModePinned, AdapterID: adapter.ID}
		if !current.IsAuto() && strings.EqualFold(current.AdapterID, adapter.ID) {
			index, choice = len(rows), current
			p.address = ""
			resolved, err := resolveNICSelection(current)
			if err == nil && resolved.HasIPv4() {
				adapter.ip = resolved.IPv4
				p.address = adapter.ip.String()
			} else {
				adapter.ip = netip.Addr{}
				p.note.SetText("已保存的网卡地址不可用，请重新选择。")
			}
		}
		cells := adapter.cells()
		if !adapter.ip.IsValid() {
			cells[1] = ""
		}
		rows = append(rows, lanNICRow{selection: choice, cells: cells})
	}
	if !current.IsAuto() && index == 0 {
		index = len(rows)
		p.address = ""
		rows = append(rows, lanNICRow{selection: current, cells: [3]string{"原网卡已找不到"}})
	}
	switch {
	case loadErr != nil:
		index, p.address = -1, ""
		p.note.SetText("网卡配置无法使用，请重选或在设置中恢复自动。")
		a.settings.nicWarning.SetText(loadErr.Error())
	case listErr != nil:
		p.note.SetText("无法读取网卡列表，请检查 Windows 网络设置。")
	case p.address == "" && p.note.Text() == "":
		p.note.SetText("找不到可分享的 IPv4，请连接网络或更换网卡。")
	}
	p.note.SetVisible(p.note.Text() != "")
	changed := !slices.Equal(p.model.rows, rows)
	if changed {
		p.model.rows = rows
		p.model.PublishRowsReset()
	}
	if changed || p.table.CurrentIndex() != index {
		_ = p.table.SetCurrentIndex(index)
	}
	a.render()
}

func (a *app) chooseNIC() {
	p := &a.nic
	if !a.ready || p.filling || !a.idle() || a.usingCloud() {
		return
	}
	index := p.table.CurrentIndex()
	if index < 0 || index >= p.model.RowCount() {
		return
	}
	sel := p.model.rows[index].selection
	if resolved, err := resolveNICSelection(sel); err != nil || (resolved != nil && !resolved.HasIPv4()) {
		a.refreshNICOptions()
		p.note.SetText("此网卡无可用 IPv4，请启用它或重新选择。")
		p.note.SetVisible(true)
		return
	}
	a.storeNIC(sel)
}

func (a *app) storeNIC(sel nicSelection) {
	err := saveNICSelection(nicConfigPath(), sel)
	// Always reload the committed selection, including after a failed write.
	a.refreshNICOptions()
	a.refreshIPv6NICOptions()
	if err != nil {
		note := a.nic.note
		if a.usingIPv6() {
			note = a.nic6.note
		}
		note.SetText("无法保存网卡设置，请检查文件权限。")
		note.SetVisible(true)
		a.settings.nicWarning.SetVisible(true)
		a.settings.nicWarning.SetText("无法保存网卡设置，请检查文件权限。")
		return
	}
	a.clearFirewallResult()
	if !a.usingCloud() {
		a.feedback.SetText("")
		a.clearStartIssue()
	}
}
