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
	tabWAN = iota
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
	input        *walk.LineEdit
	instructions *walk.TextEdit
	copy, join   *walk.PushButton
	injectRole   *walk.ComboBox
	injectHost   *walk.LineEdit
	injectPatch  *walk.CheckBox
	injectBtn    *walk.PushButton
	injectRemove *walk.PushButton
	injectNote   *walk.Label
	injecting    bool
}

func (a *app) playPage() TabPage {
	p := &a.play
	return page("开始联机",
		bar(heading("和朋友一起开局"), HSpacer{}, action("用 Steam 启动文明 VI", func() { a.launch(false) })),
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
		heading("公网直连（injciv6 v0.4.1 注入）"),
		note("以管理员身份运行 CivLink，先启动游戏并停留在主菜单，再注入网络组件。房主也需注入才能使用覆盖网与引擎补丁。"),
		bar(Label{Text: "身份"},
			ComboBox{AssignTo: &p.injectRole, Model: []string{"客机", "房主"}, MinSize: Size{Width: 96}},
			Label{Text: "房主地址"},
			LineEdit{AssignTo: &p.injectHost, StretchFactor: 1, MaxLength: 255, CueBanner: "房主的 IP 或域名（房主可留空）"}),
		bar(CheckBox{AssignTo: &p.injectPatch, Text: "引擎内存补丁", Checked: true}, HSpacer{},
			PushButton{AssignTo: &p.injectBtn, Text: "注入游戏", MinSize: Size{Height: 31}, OnClicked: a.doInject},
			PushButton{AssignTo: &p.injectRemove, Text: "移除注入", MinSize: Size{Height: 31}, OnClicked: a.doRemove},
			action("刷新状态", a.refreshInject)),
		Label{AssignTo: &p.injectNote, TextColor: teal, Text: "正在检查游戏进程…"})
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
