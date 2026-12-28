package ui

import (
	"civlink/core/netx"
	"fmt"
	"github.com/lxn/walk"
	. "github.com/lxn/walk/declarative"
	"time"
)

func (a *app) hostPage() TabPage {
	return page("发出邀请", heading("选择朋友能访问的地址"),
		note("同一网络可选局域网地址。异地时优先使用双方已连接的虚拟局域网，公网地址需要对方可达。"),
		bar(ComboBox{AssignTo: &a.addrList, StretchFactor: 1, OnCurrentIndexChanged: a.updateInvite}, action("刷新地址", a.refreshAddresses)),
		note("分享码可还原为 IP，请只发给可信好友。复制邀请不会自动发消息或创建游戏房间。"),
		readBox(&a.invite, 108),
		bar(action("复制完整邀请", func() {
			if a.current() != nil {
				a.copy(a.invite, "邀请")
			}
		}), action("仅复制短码", a.copyCode), HSpacer{},
			PushButton{AssignTo: &a.respond, Text: "开启 120 秒临时应答", MinSize: Size{Width: 182, Height: 32}, OnClicked: a.toggleResponder}),
		Label{AssignTo: &a.hostNote, TextColor: teal, Text: "临时应答已关闭。此功能供建房前测通，建房前请手动停止或等待倒计时结束。"},
		note("临时应答期间会在本机网络接口使用 UDP 62056 和 62900。程序退出时也会释放端口。"))
}
func (a *app) refreshAddresses() {
	previous := a.current()
	var addrs []netx.LocalAddr
	if a.online != nil {
		addrs, _ = netx.ListLocalAddrs(a.online.IPv6.Public, a.online.IPv6.OK, a.online.IPv4.Public)
	} else {
		addrs, _ = netx.ListLocalAddrs("", false, "")
	}
	index := 0
	a.addresses = addrs
	var labels []string
	for i, ip := range addrs {
		if (previous != nil && ip.Addr == previous.Addr) || (previous == nil && ip.Recommended) {
			index = i
		}
		labels = append(labels, ip.TypeLabel()+"    "+ip.Addr.String()+"    "+ip.Adapter)
	}
	if len(labels) == 0 {
		labels = append(labels, "未发现可用地址，请连接网络后刷新")
	}
	a.addrList.SetModel(labels)
	a.addrList.SetCurrentIndex(index)
	a.updateInvite()
}
func (a *app) current() *netx.LocalAddr {
	i := a.addrList.CurrentIndex()
	if i < 0 || i >= len(a.addresses) {
		return nil
	}
	return &a.addresses[i]
}
func (a *app) updateInvite() {
	if !a.ready {
		return
	}
	x := a.current()
	if x == nil {
		a.invite.SetText("")
		return
	}
	c, e := netx.EncodeShareCode(x.Addr)
	if e != nil {
		a.invite.SetText("")
		return
	}
	a.invite.SetText(netx.InviteText(x.Addr.String(), c))
}
func (a *app) copyCode() {
	if ip := a.current(); ip != nil {
		c, e := netx.EncodeShareCode(ip.Addr)
		if e == nil && walk.Clipboard().SetText(c) == nil {
			a.say("已复制短码，请仅发给可信好友")
			return
		}
		a.invite.SetFocus()
		a.invite.SetTextSelection(0, -1)
		a.say("复制失败，请手动复制短码")
	}
}
func (a *app) stopResponder() {
	a.responder.Stop()
	a.respond.SetText("开启 120 秒临时应答")
	a.hostNote.SetText("已停止临时应答，端口已释放。请在游戏中创建局域网房间。")
}
func (a *app) toggleResponder() {
	if a.responder.Running() {
		a.stopResponder()
		return
	}
	a.responder.Hits.Store(0)
	ok, failed, e := a.responder.Start()
	if e != nil {
		a.hostNote.SetText("端口不可用，请确认游戏或其他联机助手是否已经占用。")
		return
	}
	a.deadline = time.Now().Add(120 * time.Second)
	a.respond.SetText("停止临时应答")
	a.hostNote.SetText(fmt.Sprintf("正在应答  ·  %d 项可用  ·  %d 项未启动", len(ok), len(failed)))
	if len(failed) > 0 {
		a.say("部分地址族或端口未启动，请核对客户端检测结果。")
	} else {
		a.say("已开启临时应答，好友可在「加入检测」中测通。")
	}
}
