package ui

import (
	"civlink/core/netx"
	"strings"

	"github.com/lxn/walk"
	. "github.com/lxn/walk/declarative"
)

type settingsPanel struct {
	editor, firewallPeer               *walk.Composite
	nic                                *walk.ComboBox
	nicSave, check, copyFix, forgetKey *walk.PushButton
	nicNote, relayNote, firewallNote   *walk.Label
	relay, peer                        *walk.LineEdit
	choices                            []nicSelection
	fillingNIC, dirtyNIC, checking     bool
	repair                             string
}

func (a *app) loadSettings() {
	a.cloudSettings = defaultCloudSettings()
	path, err := cloudSettingsPath()
	if err == nil {
		var saved cloudSettings
		saved, err = readCloudSettings(path)
		if err == nil {
			a.cloudSettings = saved
		}
	}
	if err != nil {
		a.settingsErr = &playIssue{"中继设置无法读取，请到设置中重新保存中继地址。", err}
	}
}

func (a *app) settingsPage() TabPage {
	p := &a.settings
	return simplePage("设置",
		Composite{AssignTo: &p.editor, Layout: VBox{MarginsZero: true, Spacing: 7}, Children: []Widget{
			heading("网络出口", 12),
			bar(ComboBox{AssignTo: &p.nic, StretchFactor: 1, OnCurrentIndexChanged: a.chooseNIC},
				PushButton{AssignTo: &p.nicSave, Text: "保存", OnClicked: a.saveNIC},
				PushButton{Text: "恢复自动", OnClicked: a.resetNIC}),
			Label{AssignTo: &p.nicNote, TextColor: dim, EllipsisMode: EllipsisEnd},
			heading("中继服务器（选填）", 12),
			bar(LineEdit{AssignTo: &p.relay, Text: a.cloudSettings.RelayAddr, CueBanner: "留空使用默认服务器", MaxLength: maxCloudEndpoint, StretchFactor: 1},
				PushButton{Text: "保存地址", OnClicked: a.saveRelay}),
			Label{AssignTo: &p.relayNote, TextColor: dim, EllipsisMode: EllipsisEnd},
			PushButton{AssignTo: &p.forgetKey, Text: "清除以前保存的开房密钥", Visible: a.cloudSettings.SaveAdmin, OnClicked: a.forgetKey},
		}},
		heading("游戏与防火墙", 12),
		Composite{AssignTo: &p.firewallPeer, Layout: VBox{MarginsZero: true, Spacing: 4}, Children: []Widget{
			Label{Text: "局域网好友的 IP 地址"},
			LineEdit{AssignTo: &p.peer, CueBanner: "只允许你要一起玩的好友", MaxLength: 80, OnTextChanged: a.clearFirewallResult},
		}},
		bar(PushButton{AssignTo: &p.check, Text: "检查防火墙状态", MinSize: Size{Width: 116}, OnClicked: a.checkFirewall},
			PushButton{AssignTo: &p.copyFix, Text: "复制修复命令", Visible: false, OnClicked: a.copyFirewallFix}, HSpacer{}),
		Label{AssignTo: &p.firewallNote, TextColor: dim, EllipsisMode: EllipsisEnd},
		VSpacer{},
	)
}

func (a *app) refreshNICOptions() {
	p := &a.settings
	p.fillingNIC = true
	defer func() { p.fillingNIC = false }()
	current, loadErr := loadNICSelection(nicConfigPath())
	adapters, listErr := netx.ListSessionAdapters()
	labels := []string{"自动选择"}
	p.choices = []nicSelection{{}}
	index := 0
	for _, adapter := range adapters {
		if adapter.ID == "" {
			continue
		}
		sel := nicSelection{Mode: netx.NICModePinned, AdapterID: adapter.ID}
		if !current.IsAuto() && strings.EqualFold(current.AdapterID, adapter.ID) {
			index, sel = len(labels), current
		}
		labels = append(labels, nicOptionLabel(adapter))
		p.choices = append(p.choices, sel)
	}
	if !current.IsAuto() && index == 0 {
		index = len(labels)
		labels = append(labels, "原网卡已找不到")
		p.choices = append(p.choices, current)
	}
	text := "使用 Radmin 时，可选择对应的虚拟网卡。"
	switch {
	case loadErr != nil:
		index = -1
		text = loadErr.Error()
	case listErr != nil:
		text = "无法读取网卡列表，可恢复自动。"
	}
	p.nic.SetModel(labels)
	p.nic.SetCurrentIndex(index)
	p.nicSave.SetEnabled(false)
	p.nicNote.SetText(text)
	if a.settingsErr != nil {
		p.relayNote.SetText("中继设置无法读取，请重新保存地址。")
	}
}

func (a *app) chooseNIC() {
	p := &a.settings
	if !a.ready || p.fillingNIC {
		return
	}
	p.dirtyNIC = true
	p.nicSave.SetEnabled(p.nic.CurrentIndex() >= 0)
}

func (a *app) saveNIC() {
	index := a.settings.nic.CurrentIndex()
	if index < 0 || index >= len(a.settings.choices) {
		return
	}
	sel := a.settings.choices[index]
	if _, err := resolveNICSelection(sel); err != nil {
		a.settings.nicNote.SetText("此网卡不可用，请启用它或重选。")
		return
	}
	a.storeNIC(sel)
}

func (a *app) resetNIC() { a.storeNIC(nicSelection{}) }

func (a *app) storeNIC(sel nicSelection) {
	p := &a.settings
	if err := saveNICSelection(nicConfigPath(), sel); err != nil {
		p.nicNote.SetText("无法保存网卡设置，请检查文件权限。")
		return
	}
	p.dirtyNIC = false
	a.refreshNICOptions()
	p.nicNote.SetText("网卡设置已保存，下次开始联机时生效。")
	a.clearFirewallResult()
	a.clearStartIssue()
}

func (a *app) saveRelay() {
	saved := a.cloudSettings
	saved.RelayAddr = strings.TrimSpace(a.settings.relay.Text())
	if saved.RelayAddr == "" {
		saved.RelayAddr = defaultCloudEndpoint
	}
	if !validCloudEndpoint(saved.RelayAddr) {
		a.settings.relayNote.SetText("请使用服务器地址和端口，例如 relay.example.com:34800")
		return
	}
	a.storeRelay(saved)
}

func (a *app) forgetKey() {
	if a.settingsErr != nil {
		a.settings.relayNote.SetText("请先修复中继地址。")
		return
	}
	saved := a.cloudSettings
	saved.SaveAdmin, saved.Admin = false, ""
	if a.storeRelay(saved) {
		a.admin.SetText("")
	}
}

func (a *app) storeRelay(saved cloudSettings) bool {
	path, err := cloudSettingsPath()
	if err == nil {
		err = writeCloudSettings(path, saved)
	}
	if err != nil {
		a.settings.relayNote.SetText("无法保存中继设置，请检查文件权限。")
		return false
	}
	a.cloudSettings, a.settingsErr = saved, nil
	a.settings.relay.SetText(saved.RelayAddr)
	a.settings.forgetKey.SetVisible(saved.SaveAdmin)
	a.settings.relayNote.SetText("中继设置已保存。")
	a.clearStartIssue()
	return true
}

func (a *app) clearStartIssue() {
	if a.session == nil && !a.armed && !a.busy {
		a.issue = nil
		a.message = "未开始"
		a.render()
	}
}

func (a *app) resetFirewall() {
	p := &a.settings
	p.firewallPeer.SetVisible(!a.usingCloud())
	p.peer.SetText("")
	a.clearFirewallResult()
}

func (a *app) clearFirewallResult() {
	p := &a.settings
	if !a.ready || p.checking {
		return
	}
	p.repair = ""
	p.copyFix.SetVisible(false)
	if a.usingCloud() {
		p.firewallNote.SetText("云玩家通常无需新增入站规则。")
	} else {
		p.firewallNote.SetText("进入游戏的局域网界面后，可检查与该好友的规则。")
	}
}

func (a *app) copyFirewallFix() {
	p := &a.settings
	if p.repair == "" {
		return
	}
	if err := walk.Clipboard().SetText(p.repair); err != nil {
		p.firewallNote.SetText("无法复制命令，请检查剪贴板后重试。")
		return
	}
	p.firewallNote.SetText("命令已复制，请在管理员 PowerShell 中审核执行。")
}

func (a *app) checkFirewall() {
	p := &a.settings
	if p.checking {
		return
	}
	a.clearFirewallResult()
	if a.usingCloud() {
		p.firewallNote.SetText("云中继使用出站连接，通常无需新增入站规则。")
		return
	}
	peer, err := parseFirewallPeer(p.peer.Text())
	if err != nil {
		p.firewallNote.SetText(err.Error())
		return
	}
	sel, err := loadNICSelection(nicConfigPath())
	if err != nil {
		p.firewallNote.SetText(err.Error())
		return
	}
	if a.session != nil {
		sel = a.session.request.nic
	}
	if a.busy || p.dirtyNIC {
		p.firewallNote.SetText("请先完成联机操作并保存网卡选择。")
		return
	}
	p.checking = true
	p.check.SetEnabled(false)
	p.peer.SetEnabled(false)
	p.firewallNote.SetText("正在检查 Windows 防火墙…")
	a.render()
	go func() {
		result, err := inspectFirewall(a.ctx, sel, peer)
		a.post(func() {
			p.checking = false
			p.check.SetEnabled(true)
			p.peer.SetEnabled(true)
			p.repair = result.command
			p.copyFix.SetVisible(p.repair != "")
			if err != nil {
				p.firewallNote.SetText(err.Error())
			} else {
				p.firewallNote.SetText(result.message)
			}
			a.render()
		})
	}()
}
