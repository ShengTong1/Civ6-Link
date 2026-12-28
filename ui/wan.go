package ui

import (
	"civlink/core/wan"
	"context"
	"errors"
	"fmt"
	"github.com/lxn/walk"
	. "github.com/lxn/walk/declarative"
	"strings"
	"time"
)

type wanPanel struct {
	create, revoke, copy, open *walk.PushButton
	code                       *walk.LineEdit
	note                       *walk.Label
	until                      time.Time
}

func (a *app) wanPage() TabPage {
	p := &a.wan
	_, owner := wan.Operator()
	info := "好友加入  ·  请先从房主处获取 CL2 邀请码。"
	if owner {
		info = "本机可管理私有节点。已有邀请未到期时，取回的是当前房间的同一份邀请。"
	}
	return page("跨网联机",
		bar(heading("异地组队"), HSpacer{}, PushButton{AssignTo: &p.open, Text: "打开组网窗口", MinSize: Size{Width: 144, Height: 33}, OnClicked: a.prepareWAN}),
		note(info),
		bar(PushButton{AssignTo: &p.create, Enabled: owner, Text: "创建或取回邀请", MinSize: Size{Height: 31}, OnClicked: func() { a.manage(false) }},
			LineEdit{AssignTo: &p.code, StretchFactor: 1, ReadOnly: true, PasswordMode: true, CueBanner: "仅节点管理者可发码"},
			PushButton{AssignTo: &p.copy, Enabled: false, Text: "复制邀请", OnClicked: a.copyWAN},
			PushButton{AssignTo: &p.revoke, Enabled: owner, Text: "关闭全组", OnClicked: func() { a.manage(true) }}),
		Label{AssignTo: &p.note, TextColor: teal, Text: "一个节点供同一组好友使用。邀请最长 12 小时，只发给可信玩家。"},
		TextEdit{ReadOnly: true, VScroll: true, StretchFactor: 1, MinSize: Size{Height: 138}, TextColor: ink, Text: "1    房主发码\r\n点击「创建或取回邀请」，复制 CL2 邀请码私发给好友。约好每个人的座位，房主用 1，好友选 2 至 8。\r\n\r\n2    每个人都连接\r\n打开组网窗口，确认系统授权后粘贴邀请码，选座位并连接。等待窗口列出其他人的座位。\r\n\r\n3    回到文明 VI\r\n使用游戏原生「多人模式 → 局域网」。房主创建游戏，好友刷新列表。结束后各自断开，房主可关闭全组。"},
		note("首次组网需从 GitHub 获取 EasyTier 组件（约 42 MB），创建虚拟网卡需 Windows 授权。"))
}
func (a *app) prepareWAN() {
	if !a.guardRoute(routeA) {
		return
	}
	p := &a.wan
	p.open.SetEnabled(false)
	a.say("正在检查组网组件，首次准备可能需要一两分钟…")
	go func() {
		e := wan.Prepare(a.ctx)
		if e == nil {
			e = wan.CheckEngine()
		}
		a.post(func() {
			p.open.SetEnabled(true)
			if e != nil {
				a.say(e.Error())
				return
			}
			if !a.guardRoute(routeA) {
				return
			}
			if a.responder.Running() {
				a.stopResponder()
			}
			if wan.OpenWindow(uintptr(a.mw.Handle())) != nil {
				a.say("组网窗口未打开。创建虚拟网卡需要 Windows 管理员权限。")
			} else {
				a.say("组网期间请保持新窗口开启。")
			}
		})
	}()
}
func (a *app) copyWAN() {
	p := &a.wan
	if !time.Now().Before(p.until) {
		a.expireWAN()
		return
	}
	if walk.Clipboard().SetText(p.code.Text()) != nil {
		a.say("剪贴板不可用，请稍后再试。")
		return
	}
	a.say("跨网邀请已复制，请私发给可信好友。注意剪贴板历史和跨设备同步。")
}
func (a *app) expireWAN() {
	p := &a.wan
	if !p.until.IsZero() && !time.Now().Before(p.until) {
		p.until = time.Time{}
		p.copy.SetEnabled(false)
		p.code.SetText("")
		p.note.SetText("邀请已过期，请重新创建。")
	}
}
func (a *app) manage(closeRoom bool) {
	if closeRoom && walk.MsgBox(a.mw, "关闭当前跨网房间", "所有成员都会断线，现有邀请码将失效。确认已保存游戏并关闭全组？", walk.MsgBoxYesNo|walk.MsgBoxIconWarning|walk.MsgBoxDefButton2) != walk.DlgCmdYes {
		return
	}
	p := &a.wan
	p.create.SetEnabled(false)
	p.revoke.SetEnabled(false)
	p.copy.SetEnabled(false)
	p.code.SetText("")
	p.until = time.Time{}
	p.note.SetText("正在联系私有节点…")
	go func() {
		r, e := wan.Manage(a.ctx, closeRoom)
		a.post(func() {
			p.create.SetEnabled(true)
			p.revoke.SetEnabled(true)
			if e != nil {
				p.note.SetText(e.Error())
				return
			}
			if closeRoom {
				p.note.SetText("已关闭全组，旧邀请已失效。约几秒后可创建新邀请。")
				return
			}
			p.until = r.Expires
			p.code.SetText(r.Code())
			p.copy.SetEnabled(true)
			p.note.SetText("邀请有效至 " + p.until.Local().Format("01-02 15:04:05") + "  ·  房主也要复制邀请并在组网窗口连接。")
		})
	}()
}

// The elevated window has no SSH management, external links or game launcher.
func RunNetwork(smoke bool) error {
	if !smoke && !wan.Elevated() {
		return errors.New("请从「跨网联机」打开组网窗口。")
	}
	var mw *walk.MainWindow
	var code *walk.LineEdit
	var status *walk.TextEdit
	var seats *walk.ComboBox
	var p2p *walk.CheckBox
	var toggle, paste *walk.PushButton
	var stop context.CancelFunc
	var finished chan struct{}
	ctx, closeWin := context.WithCancel(context.Background())
	defer closeWin()
	show := func(msg string) { status.SetText(msg) }
	idle := "请输入房主的 CL2 邀请码。连接时会创建 CivLink2 网卡，关闭此窗口将断开网络。"
	profile := func() wan.P2PProfile {
		p := wan.P2PProfile{}
		if p2p != nil && p2p.Checked() {
			p.EnableP2P = true
		}
		return p
	}
	preview := func() {
		if code == nil || status == nil || toggle == nil || stop != nil {
			return
		}
		r, e := wan.Parse(code.Text(), time.Now())
		toggle.SetEnabled(e == nil)
		if strings.TrimSpace(code.Text()) == "" {
			show(idle)
			return
		}
		if e != nil {
			show(e.Error())
			return
		}
		show(fmt.Sprintf("节点 %s  ·  失效时间 %s\r\n确认邀请来自可信房主后再连接。", r.Hub, r.Expires.Local().Format("01-02 15:04:05")))
	}
	click := func() {
		if stop != nil {
			toggle.SetEnabled(false)
			show("正在断开…")
			stop()
			return
		}
		room, e := wan.Parse(code.Text(), time.Now())
		if e != nil {
			show(e.Error())
			return
		}
		guard := &app{ctx: ctx}
		blocked, reason := guard.guardCheck(routeA)
		guard.reader.Close()
		if blocked {
			show(reason)
			return
		}
		seat := seats.CurrentIndex() + 1
		sub, cancel := context.WithCancel(ctx)
		stop = cancel
		code.SetEnabled(false)
		seats.SetEnabled(false)
		paste.SetEnabled(false)
		if p2p != nil {
			p2p.SetEnabled(false)
		}
		toggle.SetText("断开")
		show("正在验证组网组件并创建虚拟网卡…")
		finished = make(chan struct{})
		go func(done chan struct{}) {
			defer close(done)
			result := wan.ConnectProfile(sub, room, seat, profile(), func(msg string) {
				if sub.Err() == nil {
					mw.Synchronize(func() {
						if sub.Err() == nil {
							show(msg)
						}
					})
				}
			})
			if ctx.Err() != nil {
				return
			}
			mw.Synchronize(func() {
				if ctx.Err() != nil {
					return
				}
				cancel()
				stop = nil
				toggle.SetText("连接")
				toggle.SetEnabled(true)
				code.SetEnabled(true)
				seats.SetEnabled(true)
				paste.SetEnabled(true)
				if p2p != nil {
					p2p.SetEnabled(true)
				}
				if result != nil {
					show(result.Error())
				} else {
					show("连接已断开。")
				}
			})
		}(finished)
	}
	seatNames := []string{"1  房主", "2  好友", "3  好友", "4  好友", "5  好友", "6  好友", "7  好友", "8  好友"}
	win := MainWindow{AssignTo: &mw, Visible: !smoke, Title: "CivLink  ·  私有跨网连接", Size: Size{Width: 684, Height: 454}, Font: Font{Family: "Microsoft YaHei UI", PointSize: 10}, Layout: VBox{Spacing: 12, Margins: Margins{Left: 20, Right: 20, Top: 18, Bottom: 16}}, Children: []Widget{
		heading("连接到好友的网络"),
		note("每人选一个不同的座位。网络仅供可信好友使用，请保管好临时凭据。"),
		bar(LineEdit{AssignTo: &code, PasswordMode: true, CueBanner: "CL2 邀请码", MaxLength: 160, OnTextChanged: preview, StretchFactor: 1}, PushButton{AssignTo: &paste, Text: "粘贴邀请", OnClicked: func() {
			s, e := walk.Clipboard().Text()
			if e != nil || len(s) > 160 {
				show("请先复制完整的 CL2 邀请码。")
				return
			}
			code.SetText(strings.TrimSpace(s))
			preview()
		}}),
		bar(Label{Text: "我的座位"}, ComboBox{AssignTo: &seats, Model: seatNames, StretchFactor: 1}, PushButton{AssignTo: &toggle, Text: "连接", MinSize: Size{Width: 120, Height: 32}, OnClicked: click}),
		CheckBox{AssignTo: &p2p, Text: "实验：尝试 P2P 直连（默认关闭，失败自动回退中继）", Checked: false},
		note("开启后会移除 --no-listener 并允许 UDP 打洞；仍保持私有模式、加密、端口白名单，且本机不替他人转发数据。若约 30 秒内没有直连对端，会自动回到纯中继基线。"),
		readBox(&status, 135), note("座位来自 CL2 路由表。节点延迟只反映本机到中继的线路，无法确认好友已进房。开启实验开关且打洞成功时，对应座位显示「直连」。"),
	}}
	if e := win.Create(); e != nil {
		return e
	}
	defer mw.Dispose()
	seats.SetCurrentIndex(0)
	preview()
	if smoke {
		code.SetText("bad")
		preview()
		if toggle.Enabled() || seats.CurrentIndex() != 0 {
			return errors.New("组网窗口校验失败")
		}
		sample, e := wan.FromHub("192.0.2.1", []byte(fmt.Sprintf("{\"credential_secret\":\"AQAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=\",\"expiry_unix\":%d}", time.Now().Add(time.Hour).Unix())), time.Now())
		if e != nil {
			return e
		}
		seats.SetCurrentIndex(7)
		code.SetText(sample.Code())
		if !toggle.Enabled() || seats.CurrentIndex() != 7 || !strings.Contains(status.Text(), "192.0.2.1") {
			return errors.New("有效邀请预览或座位选择失败")
		}
		// The experimental P2P switch must be present, default off, and carry
		// the explanatory label. It is only read when connecting.
		if p2p == nil || p2p.Checked() || !strings.Contains(p2p.Text(), "实验") || !strings.Contains(p2p.Text(), "默认关闭") {
			return errors.New("组网窗口缺少默认关闭的实验 P2P 开关")
		}
		fmt.Println("PASS: network window, invalid invite blocked, valid invitation preview, seat 8, experimental P2P off by default")
		return nil
	}
	mw.Closing().Attach(func(_ *bool, _ walk.CloseReason) { closeWin() })
	mw.Run()
	closeWin()
	if finished != nil {
		<-finished
	}
	return nil
}
