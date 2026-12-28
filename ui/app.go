package ui

import (
	"civlink/core/flow"
	"civlink/core/ipc"
	"civlink/core/netx"
	"civlink/core/quality"
	"context"
	"fmt"
	"github.com/lxn/walk"
	. "github.com/lxn/walk/declarative"
	"strings"
	"time"
)

var ink = walk.RGB(28, 55, 80)
var teal = walk.RGB(0, 106, 98)
var dim = walk.RGB(72, 93, 111)

const version = "2.0.3"

type app struct {
	wan                                                                 wanPanel
	play                                                                playPanel
	lan                                                                 lanPanel
	ctx                                                                 context.Context
	mw                                                                  *walk.MainWindow
	tabs                                                                *walk.TabWidget
	footer, game, joinNote, hostNote, monitorNote, overlayNote, netNote *walk.Label
	addrList, historyList                                               *walk.ComboBox
	addresses                                                           []netx.LocalAddr
	invite, input, results, events, report, self                        *walk.TextEdit
	probe, respond, demoButton, netCheck, simulate                      *walk.PushButton
	ticket                                                              flow.Ticket
	responder                                                           netx.Responder
	deadline                                                            time.Time
	model                                                               *table
	live, demo                                                          quality.History
	demoOn                                                              bool
	reader                                                              ipc.StateReader
	ready                                                               bool
	recent                                                              []string
	latest                                                              []netx.Result
	checked                                                             time.Time
	online                                                              *netx.DiagReport
	sample                                                              func() routeState // test hook for the track guard
	msg                                                                 string            // last say() text; used when no window exists
	route                                                               string            // persisted track choice: routeA / routeB
	home                                                                homePanel
}

// restoreRoute applies the persisted track choice after widgets exist.
func (a *app) restoreRoute() {
	choice := a.routeChoice()
	if choice != routeA && choice != routeB {
		choice = routeA
	}
	a.route = choice
	if a.play.routeA != nil && a.play.routeB != nil {
		a.play.routeA.SetChecked(choice == routeA)
		a.play.routeB.SetChecked(choice == routeB)
	}
	if a.play.routeNote != nil {
		if choice == routeA {
			a.play.routeNote.SetText("已选择路线 A（CL2 / 免注入）。启动时会检查路线 B 是否已卸载。")
		} else {
			a.play.routeNote.SetText("已选择路线 B（injciv6 注入）。启动时会检查路线 A 是否已停止。")
		}
	}
	a.updateHome()
}

// setRoute persists the chosen main track and updates the visible state.
func (a *app) setRoute(choice string) bool {
	if choice != routeA && choice != routeB {
		choice = routeA
	}
	if choice == routeA && !a.stopBridgeInjection() {
		a.restoreRoute()
		return false
	}
	a.route = choice
	if err := writeRoutePref(choice); err != nil {
		a.say("无法保存联机路线选择：" + err.Error())
	}
	a.restoreRoute()
	return true
}

// requestRouteA starts the CL2 track: it needs the other track stopped.
func (a *app) startRouteA() {
	if !a.setRoute(routeA) || !a.guardRoute(routeA) {
		return
	}
	a.tabs.SetCurrentIndex(tabWAN)
	a.say("路线 A：请打开组网窗口并连接 CL2。")
}

func (a *app) startRouteB() {
	a.setRoute(routeB)
	if !a.guardRoute(routeB) {
		return
	}
	a.tabs.SetCurrentIndex(tabPlay)
	if a.play.injectNote != nil {
		if !ipc.IsAdmin() {
			a.play.injectNote.SetText(adminHint)
		} else {
			a.play.injectNote.SetText("路线 B：先启动游戏并停留在主菜单，再点「注入游戏」。")
		}
	}
}

func (a *app) routeChoice() string {
	if a.route == "" {
		a.route = readRoutePref()
	}
	return a.route
}

func heading(t string) Label {
	return Label{Text: t, Font: Font{Family: "Microsoft YaHei UI", PointSize: 15, Bold: true}, TextColor: ink}
}
func note(t string) Label { return Label{Text: t, TextColor: dim} }
func bar(items ...Widget) Composite {
	return Composite{Layout: HBox{MarginsZero: true, Spacing: 8}, Children: items}
}
func page(title string, items ...Widget) TabPage {
	return TabPage{Title: "  " + title + "  ", Layout: VBox{Margins: Margins{Left: 18, Top: 15, Right: 18, Bottom: 14}, Spacing: 11}, Children: items}
}
func action(label string, fn func()) PushButton {
	return PushButton{Text: label, OnClicked: fn, MinSize: Size{Width: 92, Height: 31}}
}
func readBox(ptr **walk.TextEdit, h int) TextEdit {
	return TextEdit{AssignTo: ptr, ReadOnly: true, VScroll: true, MinSize: Size{Height: h}, StretchFactor: 1, TextColor: ink}
}
func (a *app) say(s string) {
	a.msg = s
	if a.footer != nil {
		a.footer.SetText(s)
	}
}
func (a *app) post(fn func()) {
	if a.ctx.Err() != nil {
		return
	}
	a.mw.Synchronize(func() {
		if a.ctx.Err() == nil {
			fn()
		}
	})
}
func (a *app) copy(e *walk.TextEdit, what string) {
	s := e.Text()
	if s == "" {
		a.say("请先生成" + what)
		return
	}
	if walk.Clipboard().SetText(s) != nil {
		e.SetFocus()
		e.SetTextSelection(0, -1)
		a.say("已选中内容，请按 Ctrl+C 复制")
		return
	}
	a.say("已复制" + what)
}
func Run(demo, smoke bool) error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a := &app{ctx: ctx, model: &table{}}
	icon, _ := walk.NewIconFromResourceId(1)
	wd := MainWindow{AssignTo: &a.mw, Title: "CivLink 2.0.3   ·   文明 VI 联机助手", Visible: !smoke,
		Font: Font{Family: "Microsoft YaHei UI", PointSize: 10},
		Size: Size{Width: 884, Height: 635}, MinSize: Size{Width: 802, Height: 575},
		Background: SolidColorBrush{Color: walk.RGB(242, 246, 249)}, Layout: VBox{Margins: Margins{Left: 16, Right: 16, Top: 12, Bottom: 10}, Spacing: 10},
		Children: []Widget{
			bar(Label{Text: "CivLink", Font: Font{Family: "Segoe UI", PointSize: 21, Bold: true}, TextColor: ink}, Label{Text: "2.0.3  /  文明 VI 联机助手", TextColor: teal}, HSpacer{}, Label{AssignTo: &a.game, Text: "本机模式", TextColor: dim}),
			TabWidget{AssignTo: &a.tabs, StretchFactor: 1, Pages: []TabPage{a.homePage(), a.wanPage(), a.playPage(), a.lanPage(), a.joinPage(), a.hostPage(), a.monitorPage(), a.diagnosticsPage(), a.testPage()}},
			Label{AssignTo: &a.footer, Text: "本机处理  ·  不自动上传诊断，不修改游戏或防火墙", TextColor: dim},
		}}
	if icon != nil {
		wd.Icon = icon
		defer icon.Dispose()
	}
	if e := wd.Create(); e != nil {
		return e
	}
	defer a.mw.Dispose()
	defer a.reader.Close()
	defer a.ticket.Reset()
	defer a.responder.Stop()
	defer a.lan.ticket.Reset()
	defer a.stopLAN()
	a.ready = true
	if !smoke {
		a.play.bridgeToggle.SetChecked(readBridgePref(bridgePrefPath()))
	}
	a.updateBridgeControls()
	a.restoreRoute()
	a.updatePlay()
	a.loadLAN()
	a.refreshAddresses()
	a.invalidate()
	a.tick()
	a.preview()
	a.historyList.SetCurrentIndex(0)
	if !smoke {
		a.refreshInject()
	}
	a.tabs.CurrentIndexChanged().Attach(func() {
		if a.tabs.CurrentIndex() == tabReport {
			a.preview()
		}
	})
	if demo {
		a.tabs.SetCurrentIndex(tabPlayers)
		a.toggleDemo()
	}
	if smoke {
		return a.smoke()
	}
	go func() {
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				a.post(a.tick)
			}
		}
	}()
	a.mw.Closing().Attach(func(canceled *bool, _ walk.CloseReason) {
		if (a.bridgeEnabled() || a.play.bridgeSession != nil) && !a.stopBridgeInjection() {
			*canceled = true
			return
		}
		cancel()
		a.stopLAN()
		a.responder.Stop()
	})
	a.mw.Run()
	return nil
}
func (a *app) joinPage() TabPage {
	return page("加入检测",
		heading("朋友发来了邀请？"),
		note("粘贴完整邀请、ICV6 分享码、房主 IP 或双栈域名。仅对你认识的房主发起测试。"),
		TextEdit{AssignTo: &a.input, MinSize: Size{Height: 66}, MaxSize: Size{Height: 82}, VScroll: true, MaxLength: 2048, OnTextChanged: a.invalidate},
		bar(action("粘贴邀请", a.paste), action("清空", func() { a.input.SetText(""); a.invalidate() }),
			ComboBox{AssignTo: &a.historyList, MinSize: Size{Width: 182}, StretchFactor: 1, Model: []string{"最近测试（本次打开）"}, OnCurrentIndexChanged: a.reuse},
			PushButton{AssignTo: &a.probe, Text: "测试连接", MinSize: Size{Width: 130, Height: 32}, OnClicked: a.testHost}),
		Label{AssignTo: &a.joinNote, TextColor: teal},
		readBox(&a.results, 125),
		note("这里只检查网络。实际入局请在游戏中打开「多人模式 → 局域网」，核对房间后加入。"))
}
func (a *app) reuse() {
	if !a.ready {
		return
	}
	i := a.historyList.CurrentIndex() - 1
	if i >= 0 && i < len(a.recent) {
		a.input.SetText(a.recent[i])
		a.historyList.SetCurrentIndex(0)
	}
}
func (a *app) paste() {
	text, e := walk.Clipboard().Text()
	if e != nil || len(text) > 4096 {
		a.say("剪贴板不可用或内容过长，请手动粘贴")
		return
	}
	a.input.SetText(strings.TrimSpace(text))
	a.invalidate()
}
func (a *app) invalidate() {
	if !a.ready {
		return
	}
	a.ticket.Reset()
	a.latest = nil
	a.probe.SetEnabled(true)
	a.probe.SetText("测试连接")
	a.joinNote.SetText("等待测试")
	a.results.SetText("请让房主在「发出邀请」中开启临时应答，或确认兼容的联机服务已在运行。\r\n\r\n两项分别检测，只有同一地址上的回应才会一起判断。")
	if strings.TrimSpace(a.input.Text()) == "" {
		a.probe.SetEnabled(false)
	}
}
func (a *app) testHost() {
	text := a.input.Text()
	in, e := netx.ParseHostInput(text)
	a.invalidate()
	if e != nil {
		a.joinNote.SetText("无法识别邀请")
		a.results.SetText(e.Error())
		return
	}
	ctx, id := a.ticket.Begin()
	a.probe.SetEnabled(false)
	a.probe.SetText("检测中…")
	a.joinNote.SetText("正在检测房间发现和对局通信")
	a.results.SetText(in.Desc + "  " + in.Warn)
	go func() {
		res, err := netx.Check(ctx, text)
		a.post(func() {
			if !a.ticket.Active(id) {
				return
			}
			a.ticket.Reset()
			a.probe.SetEnabled(true)
			a.probe.SetText("重新测试")
			if err != nil {
				a.joinNote.SetText("未完成检测")
				a.results.SetText(err.Error())
				return
			}
			a.latest = res
			a.checked = time.Now()
			a.joinNote.SetText(a.checked.Format("15:04:05") + "  ·  " + res[0].Family() + "  ·  " + res[0].Summary())
			var b strings.Builder
			for _, r := range res {
				fmt.Fprintf(&b, "%s\r\n%s\r\n\r\n", r.Addr, r.Details())
			}
			if in.Warn != "" {
				b.WriteString(in.Warn)
			}
			a.results.SetText(b.String())
			hosts := []string{in.Host}
			for _, h := range a.recent {
				if h != in.Host && len(hosts) < 5 {
					hosts = append(hosts, h)
				}
			}
			a.recent = hosts
			a.historyList.SetModel(append([]string{"最近测试（本次打开）"}, hosts...))
			a.historyList.SetCurrentIndex(0)
		})
	}()
}
