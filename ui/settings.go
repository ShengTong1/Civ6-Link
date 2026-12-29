package ui

import (
	"strings"

	"github.com/lxn/walk"
	. "github.com/lxn/walk/declarative"
)

type settingsPanel struct {
	drawer, relayEditor                   *walk.Composite
	check, copyFix, forgetKey, restoreNIC *walk.PushButton
	nicWarning, relayNote, firewallNote   *walk.Label
	relay, peer                           *walk.LineEdit
	checking                              bool
	repair                                string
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

func (a *app) settingsDrawer() Composite {
	p := &a.settings
	relayAddr := a.cloudSettings.RelayAddr
	if relayAddr == defaultCloudEndpoint {
		relayAddr = ""
	}
	relayNote := ""
	if a.settingsErr != nil {
		relayNote = a.settingsErr.Error()
	}
	return Composite{
		AssignTo: &p.drawer, Visible: false, StretchFactor: 1,
		Layout: VBox{Spacing: 8, Margins: Margins{Left: 16, Right: 16, Top: 10, Bottom: 10}},
		Children: []Widget{
			Composite{AssignTo: &p.relayEditor, Layout: VBox{MarginsZero: true, Spacing: 6}, Children: []Widget{
				heading("云中继服务器", 12),
				bar(LineEdit{AssignTo: &p.relay, Text: relayAddr, CueBanner: "留空使用内置服务器", MaxLength: maxCloudEndpoint, StretchFactor: 1},
					PushButton{Text: "保存地址", OnClicked: a.saveRelay}),
				Label{AssignTo: &p.relayNote, Text: relayNote, TextColor: dim, EllipsisMode: EllipsisEnd},
				PushButton{AssignTo: &p.forgetKey, Text: "清除以前保存的开房密钥", Visible: a.cloudSettings.SaveAdmin, OnClicked: a.forgetKey},
			}},
			heading("局域网防火墙", 12),
			bar(Label{Text: "好友 IP 地址"}, LineEdit{AssignTo: &p.peer, StretchFactor: 1, CueBanner: "只检查与这位好友的联机规则", MaxLength: 80, OnTextChanged: a.clearFirewallResult}),
			bar(PushButton{AssignTo: &p.check, Text: "检查防火墙状态", MinSize: Size{Width: 116}, OnClicked: a.checkFirewall},
				PushButton{AssignTo: &p.copyFix, Text: "复制修复命令", Visible: false, OnClicked: a.copyFirewallFix}, HSpacer{}),
			Label{AssignTo: &p.firewallNote, TextColor: dim, EllipsisMode: EllipsisEnd},
			Label{AssignTo: &p.nicWarning, TextColor: warning, EllipsisMode: EllipsisEnd},
			bar(PushButton{AssignTo: &p.restoreNIC, Text: "恢复自动", Visible: false, OnClicked: func() { a.storeNIC(nicSelection{}) }}, HSpacer{}),
			VSpacer{},
		},
	}
}

func (a *app) toggleSettings() { a.showSettings(!a.settings.drawer.Visible()) }

func (a *app) showSettings(open bool) {
	p := &a.settings
	if open && a.idle() && !p.checking {
		a.refreshNICOptions()
	}
	a.tabs.SetVisible(!open)
	p.drawer.SetVisible(open)
	a.settingsButton.SetText("⚙ 设置")
	if open {
		a.settingsButton.SetText("关闭设置")
	}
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
	saved := a.cloudSettings
	saved.SaveAdmin, saved.Admin = false, ""
	if a.storeRelay(saved) {
		a.cloud.admin.SetText("")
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
	if saved.RelayAddr == defaultCloudEndpoint {
		a.settings.relay.SetText("")
	} else {
		a.settings.relay.SetText(saved.RelayAddr)
	}
	a.settings.forgetKey.SetVisible(saved.SaveAdmin)
	a.settings.relayNote.SetText("中继设置已保存。")
	if a.usingCloud() {
		a.clearStartIssue()
	}
	return true
}

func (a *app) clearStartIssue() {
	if a.idle() {
		a.issue = nil
		a.message = "未开始"
		a.render()
	}
}

func (a *app) resetFirewall() {
	a.settings.peer.SetText("")
	a.clearFirewallResult()
}
func (a *app) clearFirewallResult() {
	p := &a.settings
	if !a.ready || p.checking {
		return
	}
	p.repair = ""
	p.copyFix.SetVisible(false)
	p.firewallNote.SetText("进入游戏的局域网界面后即可检查。")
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
	if a.busy {
		p.firewallNote.SetText("请等待联机操作结束后再检查。")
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
	if a.session != nil && !a.session.request.cloud {
		sel = a.session.request.nic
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
