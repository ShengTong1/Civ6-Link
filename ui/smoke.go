package ui

import (
	"civlink/core/netx"
	"fmt"
	"net/netip"
	"strings"
	"time"
)

func (a *app) smoke() error {
	for i := 0; i < tabCount; i++ {
		if e := a.tabs.SetCurrentIndex(i); e != nil {
			return e
		}
	}
	p := &a.play
	if p.bridgeToggle == nil || p.bridgeToggle.Checked() || !p.bridgeSettings.Enabled() || p.bridgeInvite.Enabled() || !p.injectHost.Enabled() {
		return fmt.Errorf("Bridge 控件默认状态错误")
	}
	p.bridgeToggle.SetChecked(true)
	p.injectRole.SetCurrentIndex(1)
	a.showNewBridgeInvite(bridgeSettings{RelayAddr: "127.0.0.1:34800", RelayToken: 1})
	if _, err := parseBridgeInvite(p.bridgeInvite.Text()); err != nil || !p.bridgeCopy.Enabled() || p.injectHost.Enabled() {
		return fmt.Errorf("Bridge 房主邀请控件状态错误")
	}
	p.injectRole.SetCurrentIndex(0)
	if p.bridgeInvite.Text() != "" || p.bridgeGenerate.Enabled() || !p.bridgeInvite.Enabled() {
		return fmt.Errorf("Bridge 客机邀请控件状态错误")
	}
	p.bridgeToggle.SetChecked(false)
	a.updateBridgeControls()
	a.play.input.SetText("steam://joinlobby/289070/109775241012345678/76561198000000000")
	if !a.play.join.Enabled() || a.play.copy.Enabled() {
		return fmt.Errorf("未识别大厅链接")
	}
	// Both main tracks must be visible on the home page, and the persisted
	// choice must be reflected without touching the real user preference.
	if a.home.chooseA == nil || a.home.chooseB == nil || a.home.status == nil {
		return fmt.Errorf("首页缺少两条主轨")
	}
	// A sample guard snapshot must be honoured: while route B is loaded,
	// starting route A must be refused and the reason surfaced.
	oldSample := a.sample
	a.sample = func() routeState { return routeState{Injected: true} }
	if a.guardRoute(routeA) {
		a.sample = oldSample
		return fmt.Errorf("路线 B 仍注入时不应允许启动路线 A")
	}
	a.sample = func() routeState { return routeState{EasyTierRunning: true, WintunInstalled: true} }
	if a.guardRoute(routeB) {
		a.sample = oldSample
		return fmt.Errorf("路线 A 仍在运行时不应允许启动路线 B")
	}
	a.sample = oldSample
	if a.route != routeA && a.route != routeB {
		return fmt.Errorf("首页路线选择无效: %q", a.route)
	}
	if strings.TrimSpace(a.home.status.Text()) == "" {
		return fmt.Errorf("首页缺少路线提示")
	}
	a.play.input.SetText("steam://run/440")
	if a.play.join.Enabled() || a.play.copy.Enabled() {
		return fmt.Errorf("未拦截非本游戏链接")
	}
	a.wan.code.SetText("CL2-DO-NOT-SHARE")
	a.wan.until = time.Now().Add(-time.Second)
	a.preview()
	if strings.Contains(a.report.Text(), "CL2-") {
		return fmt.Errorf("跨网邀请意外出现在报告中")
	}
	a.expireWAN()
	if a.wan.code.Text() != "" || a.wan.copy.Enabled() {
		return fmt.Errorf("过期跨网邀请未清理")
	}
	a.play.input.SetText("CODEdemo")
	if a.play.join.Enabled() || !a.play.copy.Enabled() {
		return fmt.Errorf("加入码按钮错误")
	}
	a.lan.input.SetText("CLAN1-PRIVATE")
	if a.lan.check.Enabled() {
		return fmt.Errorf("测试码错误")
	}
	a.preview()
	if strings.Contains(a.report.Text(), "CODEdemo") || strings.Contains(a.report.Text(), "CLAN1-") {
		return fmt.Errorf("匿名摘要泄露输入")
	}
	a.lan.input.SetText("")
	a.lan.summary = "临时测试结果"
	a.lan.at = time.Now().Add(-61 * time.Second)
	a.tickLAN()
	a.preview()
	if a.lan.summary != "" || strings.Contains(a.report.Text(), "临时测试结果") {
		return fmt.Errorf("局域网结果超时未清除")
	}
	a.play.input.SetText("")
	code, e := netx.EncodeShareCode(netip.MustParseAddr("192.0.2.20"))
	if e != nil {
		return e
	}
	a.input.SetText(netx.InviteText("", code))
	a.invalidate()
	if !a.probe.Enabled() {
		return fmt.Errorf("检测没有启用")
	}
	a.input.SetText("")
	a.invalidate()
	if a.probe.Enabled() {
		return fmt.Errorf("输入清空后仍可检测")
	}
	if !a.demoOn {
		a.toggleDemo()
	}
	a.preview()
	if !strings.Contains(a.overlayNote.Text(), "房主 RTT 32 ms") || a.model.RowCount() != 3 || !strings.Contains(a.report.Text(), "模拟") || strings.Contains(a.report.Text(), code) {
		return fmt.Errorf("演示或匿名摘要错误")
	}
	a.toggleDemo()
	a.preview()
	if strings.Contains(a.overlayNote.Text(), "房主 RTT 32 ms") || strings.Contains(a.report.Text(), "模拟示例") {
		return fmt.Errorf("残留演示数据")
	}
	a.latest = []netx.Result{{Addr: netip.MustParseAddr("192.0.2.20"), Game: netx.PortProbe{Outcome: netx.ProbeTimeout}, Discovery: netx.PortProbe{Outcome: netx.ProbeOK, Resp: &netx.ProbeResp{ResponderKind: netx.ResponderGUI}}}}
	a.checked = time.Now()
	a.preview()
	if strings.Contains(a.report.Text(), "192.0.2.20") || !strings.Contains(a.report.Text(), "部分可达") {
		return fmt.Errorf("诊断摘要检查失败")
	}
	a.checked = time.Now().Add(-2 * time.Minute)
	a.tick()
	if len(a.latest) != 0 {
		return fmt.Errorf("过期状态未清除")
	}
	fmt.Println("PASS: 9 tabs, dual main tracks, native invitations, LAN validation, input invalidation, 3 demo rows, anonymization, demo reset, expiry")
	return nil
}
