package ui

import (
	"civlink/core/netx"
	"strings"

	"github.com/lxn/walk"
)

type lanNICPanel struct {
	combo   *walk.ComboBox
	note    *walk.Label
	choices []nicSelection
	filling bool
	loadErr error
	address string
}

func (a *app) refreshNICOptions() {
	p := &a.nic
	p.filling = true
	defer func() { p.filling = false }()
	current, loadErr := loadNICSelection(nicConfigPath())
	adapters, listErr := netx.ListSessionAdapters()
	p.loadErr = loadErr
	labels := []string{"自动选择"}
	p.choices = []nicSelection{{}}
	index := 0
	for _, adapter := range adapters {
		if adapter.ID == "" {
			continue
		}
		ip, hasIPv4 := adapter.PrimaryAddr(4)
		if !adapter.Up || !hasIPv4 {
			continue
		}
		choice := nicSelection{Mode: netx.NICModePinned, AdapterID: adapter.ID}
		if !current.IsAuto() && strings.EqualFold(current.AdapterID, adapter.ID) {
			index, choice = len(labels), current
			if current.IPv4 != "" {
				if resolved, err := resolveNICSelection(current); err == nil && resolved.HasIPv4() {
					ip = resolved.IPv4
				}
			}
		}
		name := []rune(adapter.Name)
		if len(name) > 17 {
			name = append(name[:16], '…')
		}
		labels = append(labels, string(name)+" ("+ip.String()+")")
		p.choices = append(p.choices, choice)
	}
	if !current.IsAuto() && index == 0 {
		index = len(labels)
		labels = append(labels, "原网卡已找不到")
		p.choices = append(p.choices, current)
	}

	p.address = ""
	switch {
	case loadErr != nil:
		index = -1
		p.note.SetText("网卡设置文件无法使用。请重新选卡，或在设置中恢复自动。")
		a.settings.nicWarning.SetText(loadErr.Error())
	case listErr != nil:
		p.note.SetText("无法读取网卡列表，请检查 Windows 网络设置。")
	default:
		p.address = lanInvite(current)
		if p.address == "" {
			p.note.SetText("未找到可分享的 IPv4。请连上网络或选择与好友共用的网卡。")
		} else {
			p.note.SetText("切换网卡时自动更新地址。")
		}
	}
	p.combo.SetModel(labels)
	p.combo.SetCurrentIndex(index)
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
		return
	}
	a.storeNIC(sel)
}

func (a *app) storeNIC(sel nicSelection) {
	if err := saveNICSelection(nicConfigPath(), sel); err != nil {
		a.refreshNICOptions()
		a.nic.note.SetText("无法保存网卡设置，请检查文件权限。")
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
