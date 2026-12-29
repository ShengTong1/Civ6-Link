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
	"github.com/lxn/win"
)

type lanNICPanel struct {
	combo     *walk.ComboBox
	note      *walk.Label
	copy      *walk.PushButton
	choices   []nicSelection
	labels    []string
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

func (n lanAdapter) label() string {
	name := []rune(n.Name)
	if len(name) > 14 {
		name = append(name[:13], '…')
	}
	metric := "未知"
	if n.hasMetric() {
		metric = strconv.FormatUint(uint64(n.Metric4), 10)
	}
	return string(name) + " · " + n.ip.String() + " · 优先级 " + metric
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
	if a.idle() && !a.usingCloud() && p.combo.Visible() &&
		time.Since(p.refreshed) >= 5*time.Second &&
		win.SendMessage(p.combo.Handle(), win.CB_GETDROPPEDSTATE, 0, 0) == 0 {
		a.refreshNICOptions()
	}
}
func (a *app) refreshNICOptions() {
	p := &a.nic
	p.refreshed = time.Now()
	p.filling = true
	defer func() { p.filling = false }()
	current, loadErr := loadNICSelection(nicConfigPath())
	adapters, listErr := netx.ListSessionAdapters()
	options, automatic := lanAdapterChoices(adapters)
	p.loadErr, p.address = loadErr, ""
	autoLabel := "自动选择"
	if automatic.ip.IsValid() {
		autoLabel += " · " + automatic.label()
		p.address = automatic.ip.String()
	}
	labels := []string{autoLabel}
	p.choices = []nicSelection{{}}
	index := 0
	p.note.SetText("")
	for _, adapter := range options {
		choice := nicSelection{Mode: netx.NICModePinned, AdapterID: adapter.ID}
		if !current.IsAuto() && strings.EqualFold(current.AdapterID, adapter.ID) {
			index, choice = len(labels), current
			p.address = ""
			resolved, err := resolveNICSelection(current)
			if err == nil && resolved.HasIPv4() {
				adapter.ip = resolved.IPv4
				p.address = adapter.ip.String()
			} else {
				p.note.SetText("已保存的网卡地址不可用，请重新选择。")
			}
		}
		labels = append(labels, adapter.label())
		p.choices = append(p.choices, choice)
	}
	if !current.IsAuto() && index == 0 {
		index = len(labels)
		p.address = ""
		labels = append(labels, "原网卡已找不到")
		p.choices = append(p.choices, current)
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
	if !slices.Equal(p.labels, labels) {
		p.labels = labels
		p.combo.SetModel(labels)
	}
	if p.combo.CurrentIndex() != index {
		p.combo.SetCurrentIndex(index)
	}
	a.render()
}

func (a *app) chooseNIC() {
	p := &a.nic
	if !a.ready || p.filling || !a.idle() || a.usingCloud() {
		return
	}
	index := p.combo.CurrentIndex()
	if index < 0 || index >= len(p.choices) {
		return
	}
	sel := p.choices[index]
	if resolved, err := resolveNICSelection(sel); err != nil || (resolved != nil && !resolved.HasIPv4()) {
		a.refreshNICOptions()
		p.note.SetText("此网卡无可用 IPv4，请启用它或重新选择。")
		p.note.SetVisible(true)
		return
	}
	a.storeNIC(sel)
}

func (a *app) storeNIC(sel nicSelection) {
	if err := saveNICSelection(nicConfigPath(), sel); err != nil {
		a.refreshNICOptions()
		a.nic.note.SetText("无法保存网卡设置，请检查文件权限。")
		a.nic.note.SetVisible(true)
		a.settings.nicWarning.SetText("无法保存网卡设置，请检查文件权限。")
		return
	}
	a.refreshNICOptions()
	a.clearFirewallResult()
	if !a.usingCloud() {
		a.feedback.SetText("")
		a.clearStartIssue()
	}
}
