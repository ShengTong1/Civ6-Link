package ui

import (
	"civlink/core/ipc"
	"civlink/core/quality"
	"fmt"
	"github.com/lxn/walk"
	. "github.com/lxn/walk/declarative"
	"time"
)

type table struct {
	walk.TableModelBase
	rows []quality.Row
}

func (m *table) RowCount() int { return len(m.rows) }
func (m *table) Value(i, j int) any {
	r := m.rows[i]
	return []string{r.Player, r.State, r.Path, r.RTT, r.P50, r.P95, r.Count, r.Peak, r.Changes}[j]
}
func (a *app) monitorPage() TabPage {
	cols := []TableViewColumn{}
	for i, t := range []string{"成员", "状态", "线路", "当前", "中位数", "P95", "样本", "最长未活跃", "切换"} {
		cols = append(cols, TableViewColumn{Title: t, Width: []int{75, 64, 98, 76, 88, 88, 55, 103, 52}[i]})
	}
	return page("玩家状态", bar(heading("本局连接质量"), HSpacer{}, PushButton{Text: "查看演示", AssignTo: &a.demoButton, OnClicked: a.toggleDemo}),
		Label{AssignTo: &a.monitorNote, TextColor: teal},
		Label{AssignTo: &a.overlayNote, TextColor: dim},
		TableView{Model: a.model, Columns: cols, MinSize: Size{Height: 139}, StretchFactor: 2, LastColumnStretched: true, NotSortableByHeaderClick: true, AlternatingRowBG: true},
		note("近 60 秒 RTT  ·  中位数需 5 个样本，P95 需 20 个。未活跃时长不等于断线时长。"),
		readBox(&a.events, 75), note("仅在已有兼容状态源时显示实际玩家。这里不加载游戏组件，也不改动正在运行的游戏。"))
}
func (a *app) toggleDemo() {
	a.demoOn = !a.demoOn
	if a.demoOn {
		a.demo = quality.Demo(time.Now())
		a.demoButton.SetText("退出演示")
	} else {
		a.demoButton.SetText("查看演示")
	}
	a.renderMonitor()
}
func (a *app) selectedHistory() *quality.History {
	if a.demoOn {
		return &a.demo
	}
	return &a.live
}
func (a *app) renderMonitor() {
	h := a.selectedHistory()
	a.overlayNote.SetText(h.Overlay())
	a.model.rows = h.Rows()
	a.model.PublishRowsReset()
	if a.demoOn {
		a.monitorNote.SetText("模拟数据  ·  3 位虚拟玩家，示例展示线路切换与延迟波动")
	} else if len(a.model.rows) == 0 {
		a.monitorNote.SetText("当前无玩家记录  ·  可点击右侧「查看演示」预览")
	} else {
		a.monitorNote.SetText(fmt.Sprintf("实时快照  ·  %d 位玩家记录  ·  仅本局有效", len(a.model.rows)))
	}
	t := h.Events()
	if a.events.Text() != t {
		a.events.SetText(t)
	}
}
func (a *app) tick() {
	a.tickLAN()
	a.expireWAN()
	if len(a.latest) > 0 && time.Since(a.checked) >= time.Minute {
		a.latest = nil
		a.joinNote.SetText("结果已超过 60 秒，请重新测试")
		a.results.SetText("测试结果已过期。")
	}
	if a.responder.Running() {
		if left := time.Until(a.deadline); left <= 0 {
			a.stopResponder()
		} else {
			a.respond.SetText(fmt.Sprintf("停止应答  ·  %d 秒", int(left.Seconds())+1))
			a.hostNote.SetText(fmt.Sprintf("本次已回应 %d 个测试包。建房前请停止临时应答。", a.responder.Hits.Load()))
		}
	}
	pid, err := ipc.GamePID()
	var snap *ipc.Snapshot
	message := "未检测到游戏"
	if err != nil {
		message = "未能确定唯一游戏实例"
	}
	if pid == 0 {
		a.reader.Close()
	} else {
		snap, err = a.reader.Read(pid)
		switch {
		case err != nil || snap.PID != pid:
			message = "游戏运行中  ·  无兼容状态源"
			snap = nil
		case !snap.Alive:
			message = "游戏状态已过期"
			a.reader.Close()
		default:
			message = "已连接只读状态源"
			if snap.Has(ipc.FlagLobbyActive) {
				message = "房间已开启"
			}
		}
	}
	if a.game.Text() != message {
		a.game.SetText(message)
	}
	a.live.Observe(snap)
	if !a.demoOn {
		a.renderMonitor()
	}
}
