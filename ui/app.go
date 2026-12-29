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

type app struct {
	ctx                                          context.Context
	mw                                           *walk.MainWindow
	tabs                                         *walk.TabWidget
	role, mode                                   *walk.ComboBox
	admin, code                                  *walk.LineEdit
	adminRow, detailsRow                         *walk.Composite
	inviteLabel, status, hint, problem, feedback *walk.Label
	paste, copyCode, start, stop                 *walk.PushButton

	settings settingsPanel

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

func note(text string) Label {
	return Label{Text: text, EllipsisMode: EllipsisEnd, TextColor: dim}
}

func heading(text string, size int) Label {
	return Label{Text: text, TextColor: ink, Font: Font{Family: "Microsoft YaHei UI", PointSize: size, Bold: true}}
}

func simplePage(title string, children ...Widget) TabPage {
	return TabPage{Title: title, Layout: VBox{Spacing: 8, Margins: Margins{Left: 16, Right: 16, Top: 14, Bottom: 14}}, Children: children}
}

func fieldLabel(text string) Label {
	return Label{Text: text, MinSize: Size{Width: 72}, MaxSize: Size{Width: 72}}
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
		Size: Size{Width: 515, Height: 435}, MinSize: Size{Width: 420, Height: 390},
		Background: SolidColorBrush{Color: walk.RGB(242, 246, 249)}, Layout: VBox{Spacing: 8},
		Children: []Widget{
			bar(heading("CivLink", 19), note("文明 VI 联机助手"), HSpacer{}),
			TabWidget{AssignTo: &a.tabs, StretchFactor: 1, Pages: []TabPage{a.playPage(), a.settingsPage()}},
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
	a.resetChoice()
	a.refreshNICOptions()
	a.tabs.CurrentIndexChanged().Attach(func() {
		if a.tabs.CurrentIndex() == 1 && !a.settings.dirtyNIC {
			a.refreshNICOptions()
		}
	})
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

func (a *app) playPage() TabPage {
	return simplePage("开始联机",
		Composite{Layout: Grid{MarginsZero: true, Columns: 2, Spacing: 8}, Children: []Widget{
			Label{Row: 0, Column: 0, Text: "你的身份", MinSize: Size{Width: 72}, MaxSize: Size{Width: 72}},
			ComboBox{Row: 0, Column: 1, AssignTo: &a.role, Model: []string{"我要建房（房主）", "我要加入（客机）"}, CurrentIndex: 0, OnCurrentIndexChanged: a.resetChoice},
			Label{Row: 1, Column: 0, Text: "联机方式", MinSize: Size{Width: 72}, MaxSize: Size{Width: 72}},
			ComboBox{Row: 1, Column: 1, AssignTo: &a.mode, Model: []string{"云中继联机（推荐）", "局域网或虚拟局域网（如 Radmin）"}, CurrentIndex: 0, OnCurrentIndexChanged: a.resetChoice},
		}},
		Composite{AssignTo: &a.adminRow, Layout: HBox{MarginsZero: true, Spacing: 8}, Children: []Widget{
			fieldLabel("开房密钥"),
			LineEdit{AssignTo: &a.admin, StretchFactor: 1, PasswordMode: true, MaxLength: 128, CueBanner: "向服务器管理员索取"},
		}},
		bar(Label{AssignTo: &a.inviteLabel, MinSize: Size{Width: 72}, MaxSize: Size{Width: 72}},
			LineEdit{AssignTo: &a.code, MaxLength: maxInviteInput, StretchFactor: 1, OnTextChanged: a.codeChanged},
			PushButton{AssignTo: &a.paste, Text: "粘贴", OnClicked: a.pasteInvite},
			PushButton{AssignTo: &a.copyCode, Text: "复制", OnClicked: a.copyInvite}),
		Label{AssignTo: &a.hint, TextColor: dim, EllipsisMode: EllipsisEnd},
		bar(PushButton{AssignTo: &a.start, Text: "开始联机", StretchFactor: 3, MinSize: Size{Height: 39}, Font: Font{Family: "Microsoft YaHei UI", PointSize: 11, Bold: true}, OnClicked: a.startPlay},
			PushButton{AssignTo: &a.stop, Text: "停止联机", StretchFactor: 1, MinSize: Size{Height: 39}, OnClicked: a.stopPlay}),
		Label{AssignTo: &a.status, TextColor: teal, Font: Font{Family: "Microsoft YaHei UI", PointSize: 12, Bold: true}, EllipsisMode: EllipsisEnd},
		Composite{AssignTo: &a.detailsRow, Layout: HBox{MarginsZero: true, Spacing: 8}, Children: []Widget{
			Label{AssignTo: &a.problem, TextColor: warning, EllipsisMode: EllipsisEnd},
			HSpacer{},
			PushButton{Text: "查看原因", OnClicked: a.showIssue},
		}},
		Label{AssignTo: &a.feedback, TextColor: dim, EllipsisMode: EllipsisEnd},
		VSpacer{},
	)
}

func (a *app) host() bool       { return a.role.CurrentIndex() == 0 }
func (a *app) usingCloud() bool { return a.mode.CurrentIndex() == 0 }

func (a *app) resetChoice() {
	if !a.ready || a.busy || a.armed {
		return
	}
	a.pending = startRequest{}
	a.message, a.issue = "未开始", nil
	a.feedback.SetText("")
	a.code.SetText("")
	a.admin.SetText(a.cloudSettings.Admin)
	a.resetFirewall()
	a.render()
}

func (a *app) render() {
	host, cloud := a.host(), a.usingCloud()
	idle := !a.busy && !a.armed && a.session == nil
	a.role.SetEnabled(idle && !a.settings.checking)
	a.mode.SetEnabled(idle && !a.settings.checking)
	a.settings.editor.SetEnabled(idle && !a.settings.checking)
	a.adminRow.SetVisible(host && cloud)
	a.admin.SetEnabled(idle)
	a.code.SetReadOnly(host || !idle)
	a.code.SetCueBanner("")
	a.inviteLabel.SetText("好友邀请")
	if host {
		a.inviteLabel.SetText("我的邀请")
	} else if !cloud {
		a.inviteLabel.SetText("房主地址")
		a.code.SetCueBanner("IP 或地址邀请码")
	}
	a.paste.SetVisible(!host)
	a.paste.SetEnabled(idle)
	a.copyCode.SetVisible(host)
	a.copyCode.SetEnabled(host && a.code.Text() != "")
	if cloud {
		a.hint.SetText("云中继传输未加密，邀请请私发给好友。")
	} else {
		a.hint.SetText("请先和好友连到同一个局域网或虚拟网络。")
	}
	a.start.SetEnabled(!a.settings.checking && (idle || (!a.busy && a.session != nil && a.session.retry)))
	a.stop.SetEnabled(!a.settings.checking && !a.busy && (a.armed || a.session != nil))
	a.stop.SetText("停止联机")
	if a.armed && a.session == nil {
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
	if a.ready && !a.host() && !a.busy && !a.armed && a.session == nil && a.issue != nil {
		a.message, a.issue = "未开始", nil
		a.render()
	}
}

func (a *app) pasteInvite() {
	value, err := walk.Clipboard().Text()
	if err != nil || len(value) > maxInviteInput {
		a.feedback.SetText("无法读取剪贴板，请手动粘贴邀请。")
		return
	}
	a.code.SetText(strings.TrimSpace(value))
	a.feedback.SetText("")
}

func (a *app) copyInvite() {
	if err := walk.Clipboard().SetText(a.code.Text()); err != nil {
		a.code.SetFocus()
		a.code.SetTextSelection(0, -1)
		a.feedback.SetText("已选中邀请，请按 Ctrl+C 复制。")
		return
	}
	a.feedback.SetText("已复制邀请，请发给好友。")
}

func (a *app) showIssue() {
	if a.issue == nil {
		return
	}
	walk.MsgBox(a.mw, "联机问题", issueDetails(a.issue), walk.MsgBoxIconInformation)
}
