package ui

import (
	"context"
	"strings"
	"time"

	"github.com/lxn/walk"
	. "github.com/lxn/walk/declarative"
)

var (
	ink     = walk.RGB(25, 46, 64)
	dim     = walk.RGB(72, 91, 107)
	teal    = walk.RGB(0, 100, 87)
	warning = walk.RGB(160, 45, 30)
)

const (
	lanTab = iota
	cloudTab
)

type playControls struct {
	role               *walk.ComboBox
	admin              *walk.LineEdit
	adminRow           *walk.Composite
	code               *walk.LineEdit
	codeLabel          *walk.Label
	copy, paste, start *walk.PushButton
}

type app struct {
	ctx                       context.Context
	mw                        *walk.MainWindow
	tabs                      *walk.TabWidget
	tabIndex                  int
	lan, cloud                playControls
	nic                       lanNICPanel
	settings                  settingsPanel
	settingsButton, stop      *walk.PushButton
	detailsRow                *walk.Composite
	status, problem, feedback *walk.Label

	ready, busy, armed, closing bool
	settingsErr                 error
	cloudSettings               cloudSettings
	session                     *playSession
	pending                     startRequest
	message                     string
	issue                       error
}

func bar(children ...Widget) Composite {
	return Composite{Layout: HBox{MarginsZero: true, Spacing: 8}, Children: children}
}
func note(text string) Label { return Label{Text: text, EllipsisMode: EllipsisEnd, TextColor: dim} }
func heading(text string, size int) Label {
	return Label{Text: text, TextColor: ink, Font: Font{Family: "Microsoft YaHei UI", PointSize: size, Bold: true}}
}
func fieldLabel(text string) Label {
	return Label{Text: text, MinSize: Size{Width: 65}, MaxSize: Size{Width: 65}}
}

func Run(smoke bool) error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a := &app{ctx: ctx, message: "未开始"}
	a.loadSettings()
	icon, _ := walk.NewIconFromResourceId(1)
	window := MainWindow{
		AssignTo: &a.mw, Title: "CivLink · 文明 VI 联机助手", Visible: false,
		Font: Font{Family: "Microsoft YaHei UI", PointSize: 10},
		Size: Size{Width: 545, Height: 460}, MinSize: Size{Width: 460, Height: 415},
		Background: SolidColorBrush{Color: walk.RGB(242, 246, 249)}, Layout: VBox{Spacing: 8},
		Children: []Widget{
			bar(heading("CivLink", 19), note("文明 VI 联机助手"), HSpacer{},
				PushButton{AssignTo: &a.settingsButton, Text: "⚙ 设置", OnClicked: a.toggleSettings}),
			TabWidget{AssignTo: &a.tabs, StretchFactor: 1, Pages: []TabPage{
				a.playPage(&a.lan, false), a.playPage(&a.cloud, true),
			}},
			a.settingsDrawer(),
			Composite{AssignTo: &a.detailsRow, Layout: HBox{MarginsZero: true, Spacing: 8}, Children: []Widget{
				Label{AssignTo: &a.problem, TextColor: warning, EllipsisMode: EllipsisEnd},
				HSpacer{}, PushButton{Text: "查看原因", OnClicked: a.showIssue},
			}},
			Label{AssignTo: &a.feedback, TextColor: dim, EllipsisMode: EllipsisEnd},
			bar(Label{AssignTo: &a.status, TextColor: teal, EllipsisMode: EllipsisEnd}, HSpacer{},
				PushButton{AssignTo: &a.stop, Text: "停止联机", MinSize: Size{Width: 104, Height: 32}, MaxSize: Size{Width: 104}, OnClicked: a.stopPlay}),
		},
	}
	if icon != nil {
		window.Icon = icon
		defer icon.Dispose()
	}
	if err := window.Create(); err != nil {
		return err
	}
	defer a.mw.Dispose()
	a.ready = true
	a.tabs.CurrentIndexChanged().Attach(a.tabChanged)
	a.resetChoice()
	a.refreshNICOptions()
	if smoke {
		return a.smoke()
	}
	a.mw.Closing().Attach(func(canceled *bool, _ walk.CloseReason) {
		if a.busy || a.settings.checking {
			*canceled = true
			a.feedback.SetText("正在处理，请稍候再关闭。")
		} else if a.session != nil {
			*canceled = true
			a.closing = true
			a.stopPlay()
		}
	})
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				a.post(a.tick)
			}
		}
	}()
	a.mw.Show()
	a.mw.Run()
	return nil
}

func (a *app) playPage(p *playControls, cloud bool) TabPage {
	title := "局域网联机"
	if cloud {
		title = "云中继联机"
	}
	rows := []Widget{
		bar(fieldLabel("你的身份"),
			ComboBox{AssignTo: &p.role, Model: []string{"我要建房（房主）", "我要加入（客机）"}, CurrentIndex: 0, OnCurrentIndexChanged: a.resetChoice}, HSpacer{}),
	}
	if cloud {
		rows = append(rows, Composite{AssignTo: &p.adminRow, Layout: HBox{MarginsZero: true, Spacing: 8}, Children: []Widget{
			fieldLabel("开房密钥"),
			LineEdit{AssignTo: &p.admin, StretchFactor: 1, PasswordMode: true, MaxLength: 128, CueBanner: "向服务器管理员索取"},
		}})
	} else {
		rows = append(rows, bar(fieldLabel("使用网卡"),
			ComboBox{AssignTo: &a.nic.combo, OnCurrentIndexChanged: a.chooseNIC}, HSpacer{}),
			Label{AssignTo: &a.nic.note, TextColor: dim, EllipsisMode: EllipsisEnd})
	}
	copyLabel := "复制地址"
	if cloud {
		copyLabel = "复制邀请"
	}
	rows = append(rows,
		bar(Label{AssignTo: &p.codeLabel, MinSize: Size{Width: 65}, MaxSize: Size{Width: 65}},
			LineEdit{AssignTo: &p.code, MaxLength: maxInviteInput, StretchFactor: 1, OnTextChanged: a.codeChanged},
			PushButton{AssignTo: &p.paste, Text: "粘贴", OnClicked: a.pasteInvite},
			PushButton{AssignTo: &p.copy, Text: copyLabel, OnClicked: a.copyInvite}),
		PushButton{AssignTo: &p.start, Text: "开始联机", MinSize: Size{Height: 39},
			Font: Font{Family: "Microsoft YaHei UI", PointSize: 11, Bold: true}, OnClicked: a.startPlay},
		VSpacer{},
	)
	if cloud {
		rows = append(rows, note("默认使用内置中继，自动选用网络。可在设置中更改服务器。"),
			note("中继传输未加密，邀请请私发给好友。"))
	} else {
		rows = append(rows, bar(note("请先和好友连到同一个局域网或虚拟网络。"), HSpacer{},
			PushButton{Text: "检查防火墙", OnClicked: func() { a.showSettings(true) }}))
	}
	return TabPage{Title: title, Layout: VBox{Spacing: 9, Margins: Margins{Left: 16, Right: 16, Top: 14, Bottom: 14}}, Children: rows}
}

func (a *app) usingCloud() bool { return a.tabIndex == cloudTab }
func (a *app) controls() *playControls {
	if a.usingCloud() {
		return &a.cloud
	}
	return &a.lan
}
func (a *app) host() bool { return a.controls().role.CurrentIndex() == 0 }
func (a *app) idle() bool { return !a.busy && !a.armed && a.session == nil }

func (a *app) tabChanged() {
	index := a.tabs.CurrentIndex()
	if !a.ready || index == a.tabIndex {
		return
	}
	if !a.idle() || a.settings.checking {
		a.tabs.SetCurrentIndex(a.tabIndex)
		return
	}
	a.tabIndex = index
	a.resetChoice()
	if !a.usingCloud() {
		a.refreshNICOptions()
	}
}

func (a *app) resetChoice() {
	if !a.ready || !a.idle() {
		return
	}
	a.pending = startRequest{}
	a.message, a.issue = "未开始", nil
	a.feedback.SetText("")
	a.lan.code.SetText("")
	a.cloud.code.SetText("")
	a.cloud.admin.SetText(a.cloudSettings.Admin)
	a.resetFirewall()
	a.render()
}

func (a *app) render() {
	p := a.controls()
	host, cloud, idle := a.host(), a.usingCloud(), a.idle()
	p.role.SetEnabled(idle)
	a.nic.combo.SetEnabled(idle)
	a.settings.relayEditor.SetEnabled(idle)
	a.settings.restoreNIC.SetEnabled(idle && !a.settings.checking)
	a.settings.restoreNIC.SetVisible(a.nic.loadErr != nil)
	a.settings.nicWarning.SetVisible(a.nic.loadErr != nil)
	if p.adminRow != nil {
		p.adminRow.SetVisible(host)
		p.admin.SetEnabled(idle)
	}
	p.code.SetReadOnly(host || !idle)
	p.code.SetCueBanner("")
	if cloud {
		p.codeLabel.SetText("好友邀请")
		if host {
			p.codeLabel.SetText("邀请码")
			p.code.SetCueBanner("开始联机后生成")
		}
	} else if host {
		p.codeLabel.SetText("我的地址")
		p.code.SetText(a.nic.address)
		p.code.SetCueBanner("请先选用有 IPv4 地址的网卡")
	} else {
		p.codeLabel.SetText("房主地址")
		p.code.SetCueBanner("IP 或 IP:端口，默认 62056")
	}
	p.paste.SetVisible(!host)
	p.paste.SetEnabled(idle)
	p.copy.SetVisible(host)
	p.copy.SetEnabled(host && p.code.Text() != "")
	p.start.SetEnabled(!a.settings.checking && (idle || (!a.busy && a.session != nil && a.session.retry)))
	a.stop.SetEnabled(!a.settings.checking && !a.busy && (a.armed || a.session != nil))
	a.stop.SetText("停止联机")
	if a.armed && !cloud {
		a.stop.SetText("取消等待")
	}
	a.status.SetText(a.message)
	a.detailsRow.SetVisible(a.issue != nil)
	if a.issue != nil {
		a.problem.SetText(a.issue.Error())
	}
}

func (a *app) post(fn func()) {
	if a.ctx.Err() == nil {
		a.mw.Synchronize(func() {
			if a.ctx.Err() == nil {
				fn()
			}
		})
	}
}
func (a *app) codeChanged() {
	if a.ready && !a.host() && a.idle() && a.issue != nil {
		a.message, a.issue = "未开始", nil
		a.render()
	}
}
func (a *app) pasteInvite() {
	value, err := walk.Clipboard().Text()
	if err != nil || len(value) > maxInviteInput {
		a.feedback.SetText("无法读取剪贴板，请手动粘贴。")
		return
	}
	a.controls().code.SetText(strings.TrimSpace(value))
	a.feedback.SetText("")
}
func (a *app) copyInvite() {
	code := a.controls().code
	if err := walk.Clipboard().SetText(code.Text()); err != nil {
		code.SetFocus()
		code.SetTextSelection(0, -1)
		a.feedback.SetText("已选中内容，请按 Ctrl+C 复制。")
		return
	}
	if a.usingCloud() {
		a.feedback.SetText("已复制邀请，请私发给好友。")
	} else {
		a.feedback.SetText("已复制地址，请发给好友。")
	}
}
func (a *app) showIssue() {
	if a.issue != nil {
		walk.MsgBox(a.mw, "联机问题", issueDetails(a.issue), walk.MsgBoxIconInformation)
	}
}
