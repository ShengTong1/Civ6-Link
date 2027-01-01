package ui

import (
	"github.com/lxn/walk"
	. "github.com/lxn/walk/declarative"
)

type settingsPanel struct {
	drawer                     *walk.Composite
	check, copyFix, restoreNIC *walk.PushButton
	allow, revoke              *walk.PushButton
	nicWarning, firewallNote   *walk.Label
	oneClickStatus             *walk.Label
	peer                       *walk.LineEdit
	checking                   bool
	oneClick, statusChecking   bool
	repair                     string
}

func (a *app) settingsDrawer() Composite {
	p := &a.settings
	card := roundedCard(
		bar(heading("防火墙检查", 13), HSpacer{},
			PushButton{Text: "联机选项", OnClicked: a.advanced},
			PushButton{Text: "状态与工具", OnClicked: a.tools}),
		bar(fieldLabel("好友 IP 地址"), LineEdit{AssignTo: &p.peer, StretchFactor: 1, CueBanner: "输入好友的 IP", MaxLength: 80, OnTextChanged: a.clearFirewallResult}),
		bar(PushButton{AssignTo: &p.allow, Text: "一键放行", MinSize: Size{Width: 92},
				ToolTipText: "需要管理员权限。请通过 CivLinkLauncher.exe 以管理员身份启动。", OnClicked: a.oneClickAllow},
			PushButton{AssignTo: &p.revoke, Text: "一键撤销", MinSize: Size{Width: 92},
				ToolTipText: "需要管理员权限。请通过 CivLinkLauncher.exe 以管理员身份启动。", OnClicked: a.oneClickRevoke},
			HSpacer{},
			Label{AssignTo: &p.oneClickStatus, TextColor: dim, EllipsisMode: EllipsisEnd}),
		bar(PushButton{AssignTo: &p.check, Text: "检查防火墙状态", MinSize: Size{Width: 116}, OnClicked: a.checkFirewall},
			PushButton{AssignTo: &p.copyFix, Text: "复制管理员修复命令", Visible: false, OnClicked: a.copyFirewallFix}, HSpacer{}),
		Label{AssignTo: &p.firewallNote, TextColor: dim, EllipsisMode: EllipsisEnd},
		Label{AssignTo: &p.nicWarning, Visible: false, TextColor: warning, EllipsisMode: EllipsisEnd},
		bar(PushButton{AssignTo: &p.restoreNIC, Text: "恢复自动", Visible: false, OnClicked: func() { a.storeNIC(nicSelection{}) }}, HSpacer{}),
		VSpacer{},
	)
	return Composite{AssignTo: &p.drawer, Visible: false, StretchFactor: 1,
		Layout: VBox{Margins: Margins{Left: 5, Top: 5, Right: 5, Bottom: 5}}, Children: []Widget{card}}
}
func (a *app) toggleSettings() { a.showSettings(!a.settings.drawer.Visible()) }

func (a *app) showSettings(open bool) {
	p := &a.settings
	if a.about.open {
		// The about page and the settings drawer share the main area; leaving
		// the about page first keeps the button captions consistent.
		a.closeAbout()
	}
	if open && a.idle() && !p.checking {
		a.refreshNICOptions()
		a.refreshIPv6NICOptions()
	}
	a.tabs.SetVisible(!open)
	p.drawer.SetVisible(open)
	a.settingsButton.SetText("⚙ 设置")
	if open {
		a.settingsButton.SetText("关闭设置")
		a.refreshOneClickStatus()
		if !oneClickAdmin() && p.firewallNote.Text() == "" {
			p.firewallNote.SetText(oneClickAdminHint())
		}
	}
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
	p.firewallNote.SetText("")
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
			p.copyFix.SetText("复制管理员修复命令")
			if result.removal {
				p.copyFix.SetText("复制管理员撤销命令")
			}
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
