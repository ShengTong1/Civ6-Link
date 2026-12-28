package ui

import (
	"civlink/core/netx"
	"civlink/core/sim"
	"fmt"
	"github.com/lxn/walk"
	. "github.com/lxn/walk/declarative"
	"os"
	"strings"
	"time"
)

func (a *app) diagnosticsPage() TabPage {
	return page("匿名诊断", heading("生成可分享的排障摘要"),
		note("联网检查会访问外部连通性与 IP 回显服务。仅点击后运行，报告不会自动发送。"),
		bar(PushButton{AssignTo: &a.netCheck, Text: "联网检查", OnClicked: a.checkOnline}, Label{AssignTo: &a.netNote, TextColor: teal, Text: "尚未检测外网"}, HSpacer{}),
		readBox(&a.report, 155),
		bar(action("刷新摘要", a.preview), HSpacer{}, action("复制摘要", func() { a.copy(a.report, "匿名摘要") }), action("另存为文本", a.save)),
		note("报告只含状态与数值。不会写入地址、房间码、原始日志、玩家昵称或本机路径。"))
}
func (a *app) checkOnline() {
	a.netCheck.SetEnabled(false)
	a.netNote.SetText("正在检查 IPv4、IPv6 和 DNS…")
	go func() {
		r := netx.RunDiagnosis(a.ctx, 4*time.Second)
		a.post(func() {
			a.online = r
			a.netCheck.SetEnabled(true)
			a.netNote.SetText(onlineText(r))
			a.refreshAddresses()
			a.preview()
		})
	}()
}
func onlineText(r *netx.DiagReport) string {
	if r == nil {
		return "尚未检测外网"
	}
	mark := func(ok bool) string {
		if ok {
			return "通过"
		}
		return "未确认"
	}
	return fmt.Sprintf("IPv4 %s   /   IPv6 %s   /   DNS AAAA %s", mark(r.IPv4.OK), mark(r.IPv6.OK), mark(r.DNSv6))
}
func (a *app) preview() {
	mode := "实时记录"
	if a.demoOn {
		mode = "玩家部分为模拟示例"
	}
	lines := []string{"CivLink " + version + "  ·  " + mode, "生成时间  " + time.Now().Format("2006-01-02 15:04:05"), onlineText(a.online), ""}
	if len(a.latest) == 0 {
		lines = append(lines, "房主网络尚未检测")
	} else {
		lines = append(lines, "房主测试时间  "+a.checked.Format("15:04:05"))
		for _, r := range a.latest {
			lines = append(lines, r.Details())
		}
	}
	if a.lan.summary != "" && time.Since(a.lan.at) < time.Minute {
		lines = append(lines, "", "局域网助手实测  "+a.lan.at.Format("15:04:05"), a.lan.summary)
	}
	lines = append(lines, "", a.selectedHistory().Summary())
	a.report.SetText(strings.Join(lines, "\r\n"))
}
func (a *app) save() {
	if a.report.Text() == "" {
		a.say("请先刷新摘要")
		return
	}
	dialog := walk.FileDialog{Title: "保存匿名摘要", FilePath: "CivLink-" + time.Now().Format("20060102-150405") + ".txt", Filter: "文本文件 (*.txt)|*.txt"}
	ok, e := dialog.ShowSave(a.mw)
	if e != nil {
		a.say("无法打开保存窗口")
		return
	}
	if !ok {
		return
	}
	if e = os.WriteFile(dialog.FilePath, []byte("\uFEFF"+a.report.Text()), 0600); e != nil {
		a.say("写入失败，请换一个可写目录")
		return
	}
	a.say("已保存匿名摘要")
}
func (a *app) testPage() TabPage {
	return page("本机自测", heading("检查邀请、UDP 收发和覆盖网"),
		note("先检查本机 UDP 回环，再用 ICV6 覆盖网模拟房间发现、直连中断和重入。无需游戏和云服务器。"),
		bar(PushButton{AssignTo: &a.simulate, Text: "运行自测", OnClicked: a.runSim}, HSpacer{}),
		readBox(&a.self, 155),
		note("这些结果只证明本机收发能力。游戏内发现、进入房间、跨网传输和回合同步需另行验证。"))
}
func (a *app) runSim() {
	a.simulate.SetEnabled(false)
	a.self.SetText("正在验证…")
	a.simulate.SetText("正在自测…")
	go func() {
		text, e := sim.FullSuite(a.ctx)
		a.post(func() {
			if e != nil {
				text = "自测未完成  ·  " + e.Error() + "\r\n\r\n" + text
			} else {
				text = "本机自测通过\r\n" + text
			}
			a.self.SetText(text)
			a.simulate.SetText("重新自测")
			a.simulate.SetEnabled(true)
		})
	}()
}
