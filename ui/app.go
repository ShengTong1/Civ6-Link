package ui

import (
	"civlink/core/netx"
	"context"
	"net/netip"
	"strings"
	"time"

	"github.com/lxn/walk"
	. "github.com/lxn/walk/declarative"
)

var (
	ink     = walk.RGB(15, 23, 42)
	dim     = walk.RGB(72, 91, 107)
	teal    = walk.RGB(0, 100, 87)
	warning = walk.RGB(160, 45, 30)
)

const (
	lanTab = iota
	ipv6Tab
	cloudTab
)

type playControls struct {
	role                        *walk.ComboBox
	admin, relay                *walk.LineEdit
	adminRow, relayRow, codeRow *walk.Composite
	code                        *walk.LineEdit
	codeLabel                   *walk.Label
	copy, paste, start          *walk.PushButton
}

type app struct {
	ctx                       context.Context
	mw                        *walk.MainWindow
	tabs                      *walk.TabWidget
	tabIndex                  int
	lan, ipv6, cloud          playControls
	lanSearch                 *walk.CheckBox
	lanSearchHint             *walk.Label
	nic                       lanNICPanel
	nic6                      ipv6NICPanel
	settings                  settingsPanel
	options                   playOptions
	about                     aboutPanel
	settingsButton, stop      *walk.PushButton
	aboutButton               *walk.PushButton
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
	return Label{Text: text, MinSize: Size{Width: 76}, MaxSize: Size{Width: 76}}
}

func Run(smoke bool) error {
	return RunPage(smoke, -1)
}

func RunPage(smoke bool, page int) error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a := &app{ctx: ctx, message: "未开始"}
	a.loadSettings()
	a.options = loadPlayOptions(playOptionsPath())
	icon, _ := walk.NewIconFromResourceId(1)
	window := MainWindow{
		AssignTo: &a.mw, Title: "CivLink · 文明 VI 联机助手", Visible: false,
		Font: Font{Family: "Microsoft YaHei UI", PointSize: 10},
		Size: Size{Width: 545, Height: 460}, MinSize: Size{Width: 460, Height: 415},
		Background: SolidColorBrush{Color: walk.RGB(248, 250, 252)}, Layout: VBox{Spacing: 8},
		Children: []Widget{
			bar(heading("CivLink", 19), note("文明 VI 联机助手"), HSpacer{},
				PushButton{AssignTo: &a.aboutButton, Text: "关于", OnClicked: a.toggleAbout},
				PushButton{AssignTo: &a.settingsButton, Text: "⚙ 设置", OnClicked: a.toggleSettings}),
			TabWidget{AssignTo: &a.tabs, StretchFactor: 1, Pages: []TabPage{
				a.playPage(&a.lan, lanTab), a.playPage(&a.ipv6, ipv6Tab), a.playPage(&a.cloud, cloudTab),
			}},
			a.settingsDrawer(),
			a.aboutPage(),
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
	polishNICTable(a.nic.table)
	polishNICTable(a.nic6.table)
	a.about.mount(a)
	a.about.updateVersion()
	a.resetChoice()
	a.refreshNICOptions()
	a.refreshIPv6NICOptions()
	if smoke {
		return a.smoke()
	}
	if page < 0 || page > 4 {
		a.restoreDirect()
	}
	a.mw.Closing().Attach(func(canceled *bool, _ walk.CloseReason) {
		if a.busy || a.settings.checking || a.settings.oneClick {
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
	a.startPage(page, true)
	a.mw.Run()
	return nil
}

// Legacy host and guest pages map to the LAN tab. No page starts a session.
func (a *app) startPage(page int, interactive bool) {
	switch page {
	case 0, 1:
		a.tabs.SetCurrentIndex(lanTab)
		a.lan.role.SetCurrentIndex(page)
	case 2, 3:
		a.showSettings(true)
		if interactive {
			a.tools()
		}
	case 4:
		a.openAbout()
	}
}

func (a *app) playPage(p *playControls, tab int) TabPage {
	cloud := tab == cloudTab
	ipv6 := tab == ipv6Tab
	title := "局域网联机"
	if cloud {
		title = "云中继联机"
	} else if ipv6 {
		title = "IPv6 直连"
	}
	roleRow := bar(fieldLabel("你的身份"),
		ComboBox{AssignTo: &p.role, Model: []string{"我要建房（房主）", "我要加入（客机）"}, CurrentIndex: 0, OnCurrentIndexChanged: a.resetChoice}, HSpacer{})
	if !cloud {
		// Reserve the LAN guest checkbox height on both direct tabs.
		roleRow.MinSize.Height = 32
	}
	if tab == lanTab {
		roleRow.Children = append(roleRow.Children, CheckBox{AssignTo: &a.lanSearch, Visible: false,
			Text: "自动搜索房间（局域网广播）", OnCheckedChanged: func() {
				if a.ready && a.idle() {
					a.codeChanged()
					a.render()
				}
			}})
	}
	rows := []Widget{roleRow}
	var addressNote **walk.Label
	if cloud {
		address := a.cloudSettings.RelayAddr
		if address == defaultCloudEndpoint {
			address = ""
		}
		rows = append(rows,
			Composite{AssignTo: &p.relayRow, Layout: HBox{MarginsZero: true, Spacing: 8}, Children: []Widget{
				fieldLabel("中继服务器"),
				LineEdit{AssignTo: &p.relay, Text: address, CueBanner: "留空使用内置服务器", MaxLength: maxCloudEndpoint, StretchFactor: 1, OnEditingFinished: a.relayEdited, OnTextChanged: a.relayChanged},
			}},
			Composite{AssignTo: &p.adminRow, Layout: HBox{MarginsZero: true, Spacing: 8}, Children: []Widget{
				fieldLabel("开房密钥"),
				LineEdit{AssignTo: &p.admin, StretchFactor: 1, PasswordMode: true, MaxLength: 128, CueBanner: "向服务器管理员索取"},
			}},
		)
	} else if ipv6 {
		rows = append(rows, a.ipv6NICRow()...)
		rows = append(rows, a.nicCopyRow(&a.nic6.copy, a.copyIPv6Address))
		addressNote = &a.nic6.note
	} else {
		rows = append(rows, a.lanNICRow()...)
		rows = append(rows, a.nicCopyRow(&a.nic.copy, a.copyInvite))
		addressNote = &a.nic.note
	}
	codeFields := []Widget{
		Label{AssignTo: &p.codeLabel, MinSize: Size{Width: 76}, MaxSize: Size{Width: 76}},
		LineEdit{AssignTo: &p.code, MaxLength: maxInviteInput, StretchFactor: 1, OnTextChanged: a.codeChanged},
	}
	if tab == lanTab {
		codeFields = append(codeFields, Label{AssignTo: &a.lanSearchHint, Visible: false, StretchFactor: 1,
			Text: "向局域网广播搜索房间，无需填写地址", TextColor: dim, EllipsisMode: EllipsisEnd})
	}
	codeFields = append(codeFields, PushButton{AssignTo: &p.paste, Text: "粘贴", MinSize: Size{Width: 90}, OnClicked: a.pasteInvite})
	if cloud {
		codeFields = append(codeFields, PushButton{AssignTo: &p.copy, Text: "复制邀请", MinSize: Size{Width: 90},
			ToolTipText: "中继传输未加密，请只把邀请发给好友。", OnClicked: a.copyInvite})
	}
	rows = append(rows, Composite{AssignTo: &p.codeRow, Layout: HBox{MarginsZero: true, Spacing: 8}, Children: codeFields})
	if addressNote != nil {
		// Keep the same line below either action even when only IPv6 has a warning.
		rows = append(rows, Label{AssignTo: addressNote, Visible: false, AlwaysConsumeSpace: true,
			MinSize: Size{Height: 18}, TextColor: warning, EllipsisMode: EllipsisEnd})
	}
	rows = append(rows,
		PushButton{AssignTo: &p.start, Text: "开始联机", MinSize: Size{Height: 42},
			Font: Font{Family: "Microsoft YaHei UI", PointSize: 12, Bold: true}, OnClicked: a.startPlay},
		VSpacer{},
	)
	if !cloud {
		rows = append(rows, bar(HSpacer{}, PushButton{Text: "检查防火墙", OnClicked: func() { a.showSettings(true) }}))
	}
	return TabPage{Title: title, Background: SolidColorBrush{Color: walk.RGB(248, 250, 252)},
		Layout: VBox{Margins: Margins{Left: 5, Top: 9, Right: 5, Bottom: 5}}, Children: []Widget{roundedCard(rows...)}}
}

// nicRowTable builds the shared three-column adapter table. The LAN and IPv6
// tabs use the same widths and label column so switching tabs or host/guest
// roles never shifts the table horizontally. The "复制地址" button no longer
// shares the table's row: a fixed 90px action slot beside the table squeezed
// the "使用网卡" label and clipped the rows (owner screenshots 02-lan-host.png
// and 03-ipv6-host.png). It now lives on its own row below the table, right
// aligned above "开始联机" (see nicCopyRow).
func nicRowTable(caption **walk.Label, table **walk.TableView, model walk.TableModel, onSelect func(), addrTitle string) Composite {
	return bar(
		Label{AssignTo: caption, Text: "使用网卡", MinSize: Size{Width: 76}, MaxSize: Size{Width: 76}, Alignment: AlignHNearVNear},
		TableView{
			AssignTo: table, Model: model, MinSize: Size{Width: 368, Height: 124}, MaxSize: Size{Height: 124},
			StretchFactor: 1, LastColumnStretched: true, NotSortableByHeaderClick: true,
			ColumnsSizable: false, ColumnsOrderable: false, AlternatingRowBG: true,
			OnCurrentIndexChanged: onSelect,
			Columns: []TableViewColumn{
				{Title: "网卡名称", Width: 156},
				{Title: addrTitle, Width: 116},
				{Title: "优先级", Width: 70},
			},
		},
	)
}

// Keep the button directly in the full-width row, like the guest paste action.
// Walk's themed button can exceed 90 DIPs and a fixed wrapper clips both edges.
func (a *app) nicCopyRow(copyBtn **walk.PushButton, onCopy func()) Composite {
	return bar(HSpacer{}, PushButton{AssignTo: copyBtn, Text: "复制地址", MinSize: Size{Width: 90}, OnClicked: onCopy})
}

func (a *app) lanNICRow() []Widget {
	return []Widget{nicRowTable(&a.nic.caption, &a.nic.table, &a.nic.model, a.chooseNIC, "IPv4 地址")}
}

func (a *app) ipv6NICRow() []Widget {
	return []Widget{nicRowTable(&a.nic6.caption, &a.nic6.table, &a.nic6.model, a.chooseIPv6NIC, "IPv6 地址")}
}
func (a *app) usingCloud() bool { return a.tabIndex == cloudTab }
func (a *app) usingIPv6() bool  { return a.tabIndex == ipv6Tab }
func (a *app) controls() *playControls {
	if a.usingCloud() {
		return &a.cloud
	}
	if a.usingIPv6() {
		return &a.ipv6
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
	if a.usingIPv6() {
		a.refreshIPv6NICOptions()
	} else if !a.usingCloud() {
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
	a.ipv6.code.SetText("")
	a.cloud.code.SetText("")
	a.cloud.admin.SetText(a.cloudSettings.Admin)
	if a.usingCloud() {
		a.feedback.SetText("云中继走系统上网出口。凭邀请入房后，在游戏局域网列表刷新。")
	}
	a.resetFirewall()
	a.render()
}

func (a *app) render() {
	p := a.controls()
	host, cloud, idle := a.host(), a.usingCloud(), a.idle()
	ipv6 := a.usingIPv6()
	search := a.tabIndex == lanTab && !host && a.lanSearch.Checked()
	p.role.SetEnabled(idle)
	a.nic.table.SetEnabled(idle)
	a.nic6.table.SetEnabled(idle)
	a.cloud.relay.SetEnabled(idle)
	a.settings.restoreNIC.SetEnabled(idle && !a.settings.checking)
	a.settings.restoreNIC.SetVisible(a.nic.loadErr != nil)
	a.settings.nicWarning.SetVisible(a.nic.loadErr != nil)
	allow, revoke := oneClickEnabled(a.settings.oneClick, a.settings.checking, idle)
	a.settings.allow.SetEnabled(allow)
	a.settings.revoke.SetEnabled(revoke)
	if cloud {
		p.adminRow.SetVisible(host)
		p.relayRow.SetVisible(host)
		p.admin.SetEnabled(idle)
		p.codeLabel.SetText("好友邀请")
		if host {
			p.codeLabel.SetText("邀请码")
		}
		p.copy.SetVisible(host)
		p.copy.SetEnabled(host && p.code.Text() != "")
	} else if ipv6 {
		a.nic6.copy.Parent().SetVisible(host)
		a.nic6.copy.SetVisible(host)
		a.nic6.copy.SetEnabled(host && a.shareAddress(true) != "")
		p.codeRow.SetVisible(!host)
		p.codeLabel.SetText("房主 IPv6")
		p.code.SetCueBanner("IPv6 地址或 [IPv6]:端口，也可粘贴邀请码")
	} else {
		a.lanSearch.SetVisible(!host)
		a.lanSearch.SetEnabled(idle)
		a.lanSearchHint.SetVisible(search)
		p.code.SetVisible(!search)
		a.nic.copy.Parent().SetVisible(host)
		a.nic.copy.SetVisible(host)
		a.nic.copy.SetEnabled(host && a.shareAddress(false) != "")
		p.codeRow.SetVisible(!host)
		p.codeLabel.SetText("房主地址")
		p.code.SetCueBanner("IP 或 IP:端口，默认 62056")
	}
	p.code.SetReadOnly(host || !idle)
	p.paste.SetVisible(!host)
	p.paste.SetEnabled(idle && !search)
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

// Once armed, a fixed session owns the exact address written to the game.
func (a *app) shareAddress(v6 bool) string {
	cfg := a.pending.direct
	if a.session != nil {
		cfg = a.session.request.direct
	}
	if (a.armed || a.busy || a.session != nil) && cfg.NICPolicy == netx.NICModePinned {
		if v6 {
			return cfg.NICIPv6
		}
		return cfg.NICIPv4
	}
	if v6 {
		return a.nic6.address
	}
	return a.nic.address
}
func (a *app) copyInvite() {
	if !a.usingCloud() && a.idle() {
		a.refreshNICOptions()
	}
	value := a.shareAddress(false)
	message := "已复制地址。"
	if a.usingCloud() {
		value = a.cloud.code.Text()
		message = "已复制邀请。"
	}
	if value == "" {
		return
	}
	if err := walk.Clipboard().SetText(value); err != nil {
		a.feedback.SetText("剪贴板不可用，请重试。")
		return
	}
	a.feedback.SetText(message)
}

// copyIPv6Address copies the host's IPv6 address (with the game port) so a guest
// can paste it directly. It is the IPv6 tab's "复制地址" action.
func (a *app) copyIPv6Address() {
	if a.idle() {
		a.refreshIPv6NICOptions()
	}
	value := a.shareAddress(true)
	if value == "" {
		return
	}
	if ap, err := netip.ParseAddr(value); err == nil {
		value = formatIPv6Endpoint(ap, netx.GamePort)
	}
	if err := walk.Clipboard().SetText(value); err != nil {
		a.feedback.SetText("剪贴板不可用，请重试。")
		return
	}
	a.feedback.SetText("已复制 IPv6 地址。")
}
func (a *app) showIssue() {
	if a.issue != nil {
		walk.MsgBox(a.mw, "联机问题", issueDetails(a.issue), walk.MsgBoxIconInformation)
	}
}
