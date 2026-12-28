package ui

import (
	"civlink/core/flow"
	"civlink/core/lan"
	"fmt"
	"github.com/lxn/walk"
	. "github.com/lxn/walk/declarative"
	"strings"
	"time"
)

type lanPanel struct {
	networks                   []lan.Network
	list                       *walk.ComboBox
	code, input                *walk.LineEdit
	refresh, open, copy, check *walk.PushButton
	group                      *walk.CheckBox
	note                       *walk.Label
	output                     *walk.TextEdit
	host                       *lan.Host
	ticket                     flow.Ticket
	running                    bool
	summary                    string
	at                         time.Time
}

func (a *app) lanPage() TabPage {
	p := &a.lan
	return page("局域网实测",
		heading("检验两台设备之间的网络"),
		note("双方先连到同一局域网或同一个虚拟网络。仅在可信网络中测试，测试码包含房主地址和临时密钥。"),
		bar(Label{Text: "房主"}, ComboBox{AssignTo: &p.list, StretchFactor: 1}, PushButton{AssignTo: &p.refresh, Text: "刷新", OnClicked: a.loadLAN}, PushButton{AssignTo: &p.open, Text: "开启 120 秒测试", MinSize: Size{Width: 145, Height: 31}, OnClicked: a.openLAN}),
		bar(LineEdit{AssignTo: &p.code, ReadOnly: true, StretchFactor: 1, CueBanner: "开启后，将这里的测试码私发给好友"}, PushButton{AssignTo: &p.copy, Text: "复制测试码", OnClicked: a.copyLAN}),
		Label{AssignTo: &p.note, TextColor: teal, Text: "测试已关闭  ·  独立使用 UDP 46286，不占用游戏端口。"},
		bar(Label{Text: "好友"}, LineEdit{AssignTo: &p.input, StretchFactor: 1, MaxLength: 128, CueBanner: "粘贴 CLAN1- 开头的测试码", OnTextChanged: a.resetLAN},
			CheckBox{AssignTo: &p.group, Text: "含 3 次定向广播", OnCheckedChanged: a.resetLAN},
			PushButton{AssignTo: &p.check, Text: "开始测试", MinSize: Size{Width: 100, Height: 31}, OnClicked: a.checkLAN}),
		readBox(&p.output, 94),
		note("只测助手间的收发。房间是否可见、能否加入，仍需在游戏中确认。"))
}
func (a *app) loadLAN() {
	p := &a.lan
	if p.host != nil {
		return
	}
	var err error
	p.networks, err = lan.Networks()
	if err != nil {
		p.note.SetText(err.Error())
	} else {
		p.note.SetText("测试已关闭  ·  独立使用 UDP 46286，不占用游戏端口。")
	}
	a.resetLAN()
	var labels []string
	selected := 0
	for i, n := range p.networks {
		labels = append(labels, n.Name+"   "+n.Prefix.String())
		if strings.HasPrefix(strings.ToLower(n.Name), "civlink2") || (strings.Contains(strings.ToLower(n.Name), "radmin") && !strings.HasPrefix(strings.ToLower(p.networks[selected].Name), "civlink2")) {
			selected = i
		}
	}
	if len(labels) == 0 {
		labels = []string{"未发现可用的 IPv4 局域网，请连接后刷新"}
	}
	p.list.SetModel(labels)
	p.list.SetCurrentIndex(selected)
	p.open.SetEnabled(len(p.networks) != 0)
	p.copy.SetEnabled(false)
}
func (a *app) openLAN() {
	p := &a.lan
	if p.host != nil {
		a.stopLAN()
		return
	}
	idx := p.list.CurrentIndex()
	if idx < 0 || idx >= len(p.networks) {
		return
	}
	h, e := lan.Start(p.networks[idx])
	if e != nil {
		p.note.SetText(e.Error())
		return
	}
	p.host = h
	p.list.SetEnabled(false)
	p.refresh.SetEnabled(false)
	p.copy.SetEnabled(true)
	p.open.SetText("停止测试")
	p.code.SetText(h.Code)
	a.tickLAN()
}
func (a *app) stopLAN() {
	p := &a.lan
	if p.host == nil {
		return
	}
	h := p.host
	h.Close()
	p.host = nil
	p.open.SetText("开启 120 秒测试")
	p.code.SetText("")
	p.list.SetEnabled(true)
	p.refresh.SetEnabled(true)
	p.copy.SetEnabled(false)
	p.note.SetText(fmt.Sprintf("测试已关闭，原码已失效  ·  已回应单播 %d 次，广播 %d 次。", h.Direct.Load(), h.Group.Load()))
}
func (a *app) copyLAN() {
	p := &a.lan
	if p.host == nil || time.Now().After(p.host.Until) {
		a.stopLAN()
		return
	}
	if walk.Clipboard().SetText(p.code.Text()) != nil {
		p.code.SetFocus()
		p.code.SetTextSelection(0, -1)
		a.say("请按 Ctrl+C 手动复制")
		return
	}
	a.say("测试码已复制，请只发给可信好友。")
}
func (a *app) tickLAN() {
	p := &a.lan
	if p.summary != "" && time.Since(p.at) >= time.Minute {
		p.summary = ""
		p.output.SetText("结果已超过 60 秒，请重新测试。")
	}
	if h := p.host; h != nil {
		select {
		case <-h.Done():
			a.stopLAN()
			return
		default:
		}
		p.note.SetText(fmt.Sprintf("剩余 %d 秒  ·  已回应单播 %d 次，广播 %d 次。", max(0, int(time.Until(h.Until).Seconds())+1), h.Direct.Load(), h.Group.Load()))
	}
}
func (a *app) resetLAN() {
	if !a.ready {
		return
	}
	p := &a.lan
	p.ticket.Reset()
	p.running = false
	p.summary = ""
	p.check.SetText("开始测试")
	text := strings.TrimSpace(p.input.Text())
	p.check.SetEnabled(text != "")
	msg := "首次回应单独计时，随后测试 20 次单播。勾选广播后，仅在单播可达时向当前子网发送 3 个测试包。"
	if text != "" {
		route, e := lan.Preview(text)
		if e != nil {
			msg = e.Error()
			p.check.SetEnabled(false)
		} else {
			msg = "本机网卡与房主地址  ·  " + route + "\r\n确认地址后点击开始测试。"
		}
	}
	p.output.SetText(msg)
}
func (a *app) checkLAN() {
	p := &a.lan
	if p.running {
		a.resetLAN()
		return
	}
	ctx, id := p.ticket.Begin()
	code, group := p.input.Text(), p.group.Checked()
	p.summary = ""
	p.running = true
	p.check.SetText("取消测试")
	p.output.SetText("正在检查双方网络，请保持房主测试开启…")
	go func() {
		r, e := lan.Check(ctx, code, group)
		a.post(func() {
			if !p.ticket.Active(id) {
				return
			}
			p.running = false
			p.ticket.Reset()
			p.check.SetText("重新测试")
			if e != nil {
				p.output.SetText(e.Error())
				return
			}
			p.summary = r.Summary()
			p.at = time.Now()
			p.output.SetText(p.summary)
		})
	}()
}
