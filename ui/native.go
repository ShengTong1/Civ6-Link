package ui

import (
	"civlink/core/ipc"
	"civlink/core/native"
	"github.com/lxn/walk"
	. "github.com/lxn/walk/declarative"
	"golang.org/x/sys/windows"
	"strings"
)

const (
	tabHome = iota
	tabWAN
	tabPlay
	tabLAN
	tabJoin
	tabHost
	tabPlayers
	tabReport
	tabSelf
	tabCount
)

type playPanel struct {
	input          *walk.LineEdit
	instructions   *walk.TextEdit
	copy, join     *walk.PushButton
	injectRole     *walk.ComboBox
	injectHost     *walk.LineEdit
	injectPatch    *walk.CheckBox
	injectBtn      *walk.PushButton
	injectRemove   *walk.PushButton
	injectNote     *walk.Label
	injecting      bool
	bridgeToggle   *walk.CheckBox
	bridgeSettings *walk.PushButton
	bridgeInvite   *walk.LineEdit
	bridgeGenerate *walk.PushButton
	bridgeCopy     *walk.PushButton
	bridgeNote     *walk.Label
	bridgeSession  *bridgeInjection
	// Live patch status from the read-only core/ipc snapshot.
	injectStatus *walk.Label
	injectPeers  *walk.Label
	// Main tracks: a is CL2 (no injection), b is injciv6 (injection).
	routeA, routeB     *walk.RadioButton
	routeNote          *walk.Label
	routeGoA, routeGoB *walk.PushButton
}

type homePanel struct {
	chooseA, chooseB *walk.RadioButton
	status           *walk.Label
	goA, goB         *walk.PushButton
}

// homePage is the default landing page: the two main tracks side by side.
func (a *app) homePage() TabPage {
	h := &a.home
	return page("首页 · 两条主轨",
		heading("选择一条联机主轨"),
		note("两条主轨并列，二选一。同时启动前会先确认另一条已彻底停止：EasyTier 进程退出、Wintun 卸载，或 injciv6 注入已卸载。"),
		Composite{Layout: VBox{MarginsZero: true, Spacing: 4}, Children: []Widget{
			RadioButton{AssignTo: &h.chooseA, Text: "路线 A  ·  CL2 / EasyTier（免注入）", OnClicked: func() { a.setRoute(routeA) }},
			note("虚拟局域网 10.216.73.0/24，走 EasyTier 私有中继，默认纯 QUIC 中继，无需向游戏注入任何组件。"),
		}},
		Composite{Layout: VBox{MarginsZero: true, Spacing: 4}, Children: []Widget{
			RadioButton{AssignTo: &h.chooseB, Text: "路线 B  ·  injciv6 注入（进程内覆盖网）", OnClicked: func() { a.setRoute(routeB) }},
			note("向文明 VI 进程注入 hookdll64.dll，走 ICV6 覆盖网与引擎内存补丁；需要管理员权限与已启动的游戏。"),
		}},
		Label{AssignTo: &h.status, TextColor: dim, Text: "当前选择：路线 A。切换路线前会检查另一条是否仍在运行。"},
		bar(PushButton{AssignTo: &h.goA, Text: "使用路线 A · 前往跨网联机", MinSize: Size{Width: 208, Height: 32}, OnClicked: a.startRouteA},
			PushButton{AssignTo: &h.goB, Text: "使用路线 B · 前往注入联机", MinSize: Size{Width: 208, Height: 32}, OnClicked: a.startRouteB}),
		note("选择会保存到本机，下次打开仍沿用。路线 A 纯中继默认关闭 P2P 实验开关，可在组网窗口中按需开启。"),
	)
}

func (a *app) updateHome() {
	if a.home.status == nil {
		return
	}
	choice := a.routeChoice()
	if choice == routeB {
		a.home.status.SetText("当前选择：路线 B（injciv6 注入）。启动前会检查 EasyTier 进程与 Wintun 是否已停止。")
	} else {
		a.home.status.SetText("当前选择：路线 A（CL2，免注入）。启动前会检查 injciv6 注入是否已卸载。")
	}
	if a.home.chooseA != nil && a.home.chooseB != nil {
		a.home.chooseA.SetChecked(choice == routeA)
		a.home.chooseB.SetChecked(choice == routeB)
	}
}

func (a *app) playPage() TabPage {
	p := &a.play
	content := page("开始联机",
		heading("两条并列主轨：选择一条开始"),
		note("路线 A 免注入，用虚拟局域网直进游戏原生局域网；路线 B 用 injciv6 注入，走进程内覆盖网。两条主轨互斥，切换前必须先停掉另一条。"),
		bar(RadioButton{AssignTo: &p.routeA, Text: "路线 A  ·  CL2 / EasyTier（免注入，虚拟局域网）", OnClicked: func() { a.setRoute(routeA) }},
			RadioButton{AssignTo: &p.routeB, Text: "路线 B  ·  injciv6 注入（进程内覆盖网）", OnClicked: func() { a.setRoute(routeB) }}),
		bar(PushButton{AssignTo: &p.routeGoA, Text: "前往路线 A · 跨网联机", MinSize: Size{Width: 196, Height: 31}, OnClicked: a.startRouteA},
			PushButton{AssignTo: &p.routeGoB, Text: "前往路线 B · 注入联机", MinSize: Size{Width: 196, Height: 31}, OnClicked: a.startRouteB}),
		Label{AssignTo: &p.routeNote, TextColor: teal, Text: "已选择路线 A。路线 B 的运行状态会在启动前检查。"},
		bar(heading("和 Steam 好友一起开局"), HSpacer{}, action("用 Steam 启动文明 VI", func() { a.launch(false) })),
		note("异地开局优先使用游戏自带的互联网模式。房主创建大厅后，通过 Steam 好友邀请或游戏内加入码组队。"),
		bar(LineEdit{AssignTo: &p.input, StretchFactor: 1, CueBanner: "游戏内加入码，或完整的 Steam 大厅链接", MaxLength: 256, OnTextChanged: a.updatePlay},
			action("粘贴", func() {
				s, e := walk.Clipboard().Text()
				if e != nil || len(s) > 256 {
					a.say("剪贴板不可用或内容过长")
					return
				}
				p.input.SetText(strings.TrimSpace(s))
			}),
			action("清空", func() { p.input.SetText("") })),
		bar(PushButton{AssignTo: &p.copy, Text: "复制游戏加入码", MinSize: Size{Height: 32}, OnClicked: a.copyGame},
			PushButton{AssignTo: &p.join, Text: "通过 Steam 加入", MinSize: Size{Height: 32}, OnClicked: func() { a.launch(true) }},
			HSpacer{}, action("测试局域网", func() { a.tabs.SetCurrentIndex(tabLAN) })),
		readBox(&p.instructions, 116),
		note("仅打开文明 VI 的 Steam 链接。请核对邀请来源，加入码和大厅链接不会写入诊断报告。"),
		heading("路线 B · injciv6 注入"),
		note("以管理员身份运行 CivLink，先启动游戏并停留在主菜单，再注入网络组件。房主也需注入才能使用覆盖网与引擎补丁。"),
		bar(Label{Text: "身份"},
			ComboBox{AssignTo: &p.injectRole, Model: []string{"客机", "房主"}, MinSize: Size{Width: 96}, OnCurrentIndexChanged: a.changeBridgeRole},
			Label{Text: "房主地址"},
			LineEdit{AssignTo: &p.injectHost, StretchFactor: 1, MaxLength: 255, CueBanner: "房主的 IP 或域名（房主可留空）"}),
		bar(CheckBox{AssignTo: &p.bridgeToggle, Text: "经云端 Bridge 中继/辅助打洞（实验性）", OnClicked: a.toggleBridge},
			PushButton{AssignTo: &p.bridgeSettings, Text: "中继设置", OnClicked: a.showBridgeSettings}),
		bar(LineEdit{AssignTo: &p.bridgeInvite, StretchFactor: 1, MaxLength: maxBridgeInvite, PasswordMode: true, CueBanner: "客机粘贴 Bridge 邀请"},
			PushButton{AssignTo: &p.bridgeGenerate, Text: "生成邀请", OnClicked: a.generateBridgeInvite},
			PushButton{AssignTo: &p.bridgeCopy, Text: "复制邀请", OnClicked: a.copyBridgeInvite}),
		Label{AssignTo: &p.bridgeNote, TextColor: dim, Text: "Bridge：未启动"},
		bar(CheckBox{AssignTo: &p.injectPatch, Text: "引擎内存补丁", Checked: true}, HSpacer{},
			PushButton{AssignTo: &p.injectBtn, Text: "注入游戏", MinSize: Size{Height: 31}, OnClicked: a.doInject},
			PushButton{AssignTo: &p.injectRemove, Text: "移除注入", MinSize: Size{Height: 31}, OnClicked: a.doRemove},
			action("刷新状态", a.refreshInject)),
		Label{AssignTo: &p.injectNote, TextColor: teal, Text: "正在检查游戏进程…"},
		Label{AssignTo: &p.injectStatus, TextColor: dim, Text: "补丁状态：等待注入后读取"},
		Label{AssignTo: &p.injectPeers, TextColor: dim, Text: "对端：等待注入后读取"})
	return TabPage{Title: content.Title, Layout: VBox{MarginsZero: true}, Children: []Widget{
		ScrollView{HorizontalFixed: true, StretchFactor: 1, Layout: content.Layout, Children: content.Children},
	}}
}

func (a *app) updatePlay() {
	if !a.ready {
		return
	}
	p := &a.play
	s := strings.TrimSpace(p.input.Text())
	_, linkErr := native.Lobby(s)
	_, codeErr := native.GameCode(s)
	p.copy.SetEnabled(codeErr == nil)
	p.join.SetEnabled(linkErr == nil)
	var msg string
	switch {
	case s == "":
		msg = "同为 Steam 玩家\r\n房主在「多人模式」选择互联网模式并创建游戏，使用好友邀请。收到邀请后可直接在 Steam 接受。\r\n\r\n跨平台 PC 玩家\r\n双方选择统一 PC 游戏模式（Unified PC Play）。房主分享游戏内的加入码，好友在游戏内输入。\r\n\r\n已连接同一局域网或虚拟网络\r\n点击「测试局域网」验证双方互通。进入游戏后在「多人模式 → 局域网」查找房间。"
	case linkErr == nil:
		msg = "已识别文明 VI 的 Steam 大厅链接。\r\n\r\n核对来源后点击「通过 Steam 加入」。Steam 和游戏会检查大厅是否存在、是否允许加入。"
	case strings.HasPrefix(strings.ToUpper(s), "CL2-"):
		msg = "这是私有网络邀请，请到「跨网联机」打开组网窗口。"
	case strings.HasPrefix(strings.ToUpper(s), "CLAN1-"):
		msg = "这是双机测试码。请切换到「局域网实测」，粘贴到好友一栏。"
	case strings.HasPrefix(strings.ToUpper(s), "ICV6-"):
		msg = "这是房主地址码。请到「加入检测」测试对方的兼容服务。单独的地址码不能打开游戏大厅。"
	case codeErr == nil:
		msg = "已识别为可能的游戏加入码，请先核对内容。\r\n\r\n点击「复制游戏加入码」，在游戏的统一 PC 游戏模式中通过加入码进入房间。是否有效由游戏确认。"
	default:
		msg = "无法识别。请仅粘贴游戏内的加入码，或完整的 steam://joinlobby/289070/… 大厅链接。"
	}
	p.instructions.SetText(msg)
}
func (a *app) copyGame() {
	s, e := native.GameCode(a.play.input.Text())
	if e != nil {
		a.say(e.Error())
		return
	}
	if walk.Clipboard().SetText(s) != nil {
		a.play.input.SetFocus()
		a.play.input.SetTextSelection(0, -1)
		a.say("请按 Ctrl+C 手动复制")
		return
	}
	a.say("加入码已复制，请在游戏内粘贴。")
}
func (a *app) launch(join bool) {
	target := native.Launch
	if join {
		var e error
		target, e = native.Lobby(a.play.input.Text())
		if e != nil {
			a.say(e.Error())
			return
		}
	} else if pid, e := ipc.GamePID(); e != nil || pid != 0 {
		a.say("请先检查已打开的游戏窗口，未重复启动。")
		return
	}
	if a.responder.Running() {
		a.stopResponder()
	}
	verb, _ := windows.UTF16PtrFromString("open")
	url, _ := windows.UTF16PtrFromString(target)
	if e := windows.ShellExecute(windows.Handle(a.mw.Handle()), verb, url, nil, nil, windows.SW_SHOWNORMAL); e != nil {
		a.say("无法打开 Steam。请检查客户端安装或在游戏平台中手动进入。")
		return
	}
	a.say("已向 Steam 发送请求，请在客户端确认。")
}
