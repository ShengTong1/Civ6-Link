package ui

import (
	"errors"
	"fmt"
	"strings"

	"github.com/lxn/walk"
	"github.com/lxn/win"
)

func (a *app) smoke() error {
	if a.tabs.CurrentIndex() != lanTab || !a.host() || a.usingCloud() || a.usingIPv6() || a.stop.Enabled() {
		return errors.New("局域网首页初始状态错误")
	}
	if a.nic.copy.Enabled() != (a.nic.address != "") {
		return errors.New("局域网房主地址未在启动前显示")
	}
	if a.nic.model.rows[0].cells != [3]string{"自动选择", "", ""} {
		return errors.New("自动选择行包含额外信息")
	}
	if err := smokeNICTable(a.nic.table); err != nil {
		return err
	}
	if err := smokeNICTable(a.nic6.table); err != nil {
		return err
	}
	if err := smokeAbout(a); err != nil {
		return err
	}
	if err := smokeCopyRow(a); err != nil {
		return err
	}
	a.showSettings(true)
	if err := a.optionsDialog(false); err != nil {
		return err
	}
	if err := a.toolsDialog(false); err != nil {
		return err
	}
	a.showSettings(false)
	a.lan.role.SetCurrentIndex(1)
	if a.lanSearch.Checked() || !windowShown(a.lanSearch) || !windowShown(a.lan.code) {
		return errors.New("局域网客机未默认手填地址")
	}
	a.startPlay()
	if a.issue == nil {
		return errors.New("局域网无效请求未被拦截")
	}
	nicIndex := a.nic.table.CurrentIndex()
	a.lan.code.SetText("192.168.1.2")
	table, start := a.nic.table.BoundsPixels(), a.lan.start.BoundsPixels()
	a.lanSearch.SetChecked(true)
	search, searchErr := a.readRequest()
	if searchErr != nil || search.direct.Mode != "vlan_broadcast" || search.direct.HostAddress != "" ||
		windowShown(a.lan.code) || !windowShown(a.lanSearchHint) || a.lan.paste.Enabled() ||
		table != a.nic.table.BoundsPixels() || start != a.lan.start.BoundsPixels() {
		return fmt.Errorf("局域网自动搜索配置或布局错误，%v", searchErr)
	}
	a.lanSearch.SetChecked(false)
	manual, manualErr := a.readRequest()
	if manualErr != nil || manual.direct.HostAddress != "192.168.1.2" || !a.lan.paste.Enabled() || !windowShown(a.lan.code) {
		return errors.New("关闭自动搜索后未恢复手填地址")
	}
	a.lanSearch.SetChecked(true)

	// IPv6 tab: host shares an IPv6 address, guest needs a valid IPv6 target.
	if err := a.tabs.SetCurrentIndex(ipv6Tab); err != nil {
		return err
	}
	if !a.usingIPv6() || a.lan.code.Text() != "" || a.nic.table.Visible() || a.lanSearch.Visible() {
		return errors.New("切换到 IPv6 页后残留局域网状态或网卡表未切换")
	}
	if a.nic6.model.rows[0].cells != [3]string{"自动选择", "", ""} {
		return errors.New("IPv6 自动选择行包含额外信息")
	}
	a.ipv6.role.SetCurrentIndex(1)
	a.ipv6.code.SetText("192.168.1.10")
	a.startPlay()
	if a.issue == nil || !strings.Contains(a.issue.Error(), "IPv4") {
		return errors.New("IPv6 客机未拒绝 IPv4 地址")
	}
	a.ipv6.code.SetText("2001:db8::1")
	req, err := a.readRequest()
	if !validSmokeIPv6(a.nic6.address, err) || req.cloud || req.direct.Mode != "ipv6" || req.direct.Role != "client" || req.direct.HostAddress != "2001:db8::1" {
		return errors.New("IPv6 客机请求未使用 ipv6 直连配置")
	}
	a.ipv6.role.SetCurrentIndex(0)
	req, err = a.readRequest()
	if !validSmokeIPv6(a.nic6.address, err) || req.direct.Mode != "ipv6" || req.direct.Role != "host" {
		return errors.New("IPv6 房主请求未使用 ipv6 直连配置")
	}

	// Cloud routing stays independent of both direct tabs.
	if err := a.tabs.SetCurrentIndex(cloudTab); err != nil {
		return err
	}
	if a.issue != nil || a.cloud.code.Text() != "" || a.stop.Enabled() || a.nic.table.Visible() || a.nic6.table.Visible() {
		return errors.New("切换云中继后残留直连状态")
	}
	if !strings.Contains(a.feedback.Text(), "系统上网出口") {
		return errors.New("云中继缺少出口提示")
	}
	a.cloud.admin.SetText("")
	a.startPlay()
	if a.issue == nil {
		return errors.New("未提示缺少开房密钥")
	}
	// Inspect a valid cloud start request without sending any traffic.
	a.cloud.admin.SetText(strings.Repeat("a", 64))
	req, err = a.readRequest()
	if err != nil || !req.cloud || !req.nic.IsAuto() {
		return errors.New("云中继启动未使用自动网卡")
	}
	a.cloud.role.SetCurrentIndex(1)
	if err := a.optionsDialog(false); err != nil {
		return err
	}
	if err := a.toolsDialog(false); err != nil {
		return err
	}
	if a.issue != nil || a.stop.Enabled() {
		return errors.New("切换云中继身份后仍保留旧错误")
	}
	a.cloud.code.SetText("***")
	a.startPlay()
	if a.issue == nil {
		return errors.New("未提示无效邀请")
	}
	if err := a.tabs.SetCurrentIndex(lanTab); err != nil {
		return err
	}
	if a.issue != nil || a.lan.code.Text() != "" || a.nic.table.CurrentIndex() != nicIndex {
		return errors.New("切回局域网时未清除临时数据或恢复网卡偏好")
	}
	for _, page := range []int{0, 1, 2, 3, 4} {
		a.startPage(page, false)
		if page < 2 && (a.tabIndex != lanTab || a.host() != (page == 0)) || page == 4 && !a.about.open {
			return errors.New("兼容启动页错误")
		}
	}
	return nil
}

func validSmokeIPv6(address string, err error) bool {
	if address != "" {
		return err == nil
	}
	return err != nil && strings.Contains(err.Error(), "自动模式未找到可用 IPv6")
}

// smokeNICTable checks the scrollbar policy and accent selection that
// polishNICTable installs on the native list views. The scroll style must be
// gone (so "开始联机"/errors never grow a scrollbar) and the accent fill must
// differ from the window background.
func smokeNICTable(tv *walk.TableView) error {
	h := tv.Handle()
	found := 0
	var first win.HWND
	for child := win.GetWindow(h, win.GW_CHILD); child != 0; child = win.GetWindow(child, win.GW_HWNDNEXT) {
		if classNameOf(child) != "SysListView32" {
			continue
		}
		found++
		if first == 0 {
			first = child
		}
		style := win.GetWindowLong(child, win.GWL_STYLE)
		if style&win.WS_VSCROLL != 0 {
			return errors.New("网卡表仍带纵向滚动条样式")
		}
		if style&win.WS_HSCROLL != 0 {
			return errors.New("网卡表仍带横向滚动条样式")
		}
	}
	if found == 0 {
		return errors.New("找不到网卡表原生列表视图")
	}
	d := tableAccentOfLV(first)
	if d == nil || d.fill == nil || d.edge == nil {
		return errors.New("网卡表未安装选中高亮画刷")
	}
	if d.fill.Color() == walk.Color(win.GetSysColor(win.COLOR_WINDOW)) || d.fill.Color() == d.edge.Color() {
		return errors.New("网卡表选中高亮与底色相同")
	}
	return nil
}

// smokeCopyRow verifies the "复制地址" button sits below the table (its top
// is at or below the table's bottom) instead of sharing the table row, so it
// can never cover the "使用网卡" label or clip the rows.
func smokeCopyRow(a *app) error {
	for _, pair := range []struct {
		name  string
		table *walk.TableView
		copy  *walk.PushButton
	}{
		{"局域网", a.nic.table, a.nic.copy},
		{"IPv6", a.nic6.table, a.nic6.copy},
	} {
		table := pair.table.BoundsPixels()
		button := pair.copy.BoundsPixels()
		row := pair.copy.Parent().BoundsPixels()
		// Hidden smoke windows can have zero bounds before the first layout.
		if pair.copy.Parent().MaxSize().Width != 0 {
			return errors.New(pair.name + "复制地址按钮所在行不应限制最大宽度")
		}
		if button.X < 0 || button.X+button.Width > row.Width {
			return fmt.Errorf("%s复制地址被裁切 button=%v row=%v", pair.name, button, row)
		}
		if row.Y+button.Y < pair.table.Parent().BoundsPixels().Y+table.Y+table.Height {
			return errors.New(pair.name + "「复制地址」按钮仍与网卡表同行")
		}
	}
	return nil
}

// smokeAbout opens and closes the about page and verifies the top bar keeps
// exactly the three play tabs, the version line is filled and closing
// restores the tab widget.
func smokeAbout(a *app) error {
	if a.tabs.Pages().Len() != 3 {
		return errors.New("顶部标签页应保持三项")
	}
	a.openAbout()
	if !a.about.open || !windowShown(a.about.page) || windowShown(a.tabs) {
		return fmt.Errorf("关于页未正确显示 open=%v page=%v tabs=%v", a.about.open, windowShown(a.about.page), windowShown(a.tabs))
	}
	if !strings.Contains(a.about.version.Text(), appVersion) {
		return errors.New("关于页缺少版本号")
	}
	if a.about.back == nil || a.about.back.Text() == "" {
		return errors.New("关于页缺少返回按钮")
	}
	a.closeAbout()
	if a.about.open || windowShown(a.about.page) || !windowShown(a.tabs) || a.aboutButton.Text() != "关于" {
		return errors.New("关于页关闭后未恢复标签页")
	}
	a.openAbout()
	a.showSettings(true)
	if a.about.open || !windowShown(a.settings.drawer) || windowShown(a.tabs) {
		return errors.New("打开设置时未正确关闭关于页")
	}
	a.showSettings(false)
	if !windowShown(a.tabs) {
		return errors.New("关闭设置后未恢复标签页")
	}
	return nil
}

// windowShown reports the WS_VISIBLE style of a window rather than the
// effective visibility. In smoke the main window is never shown, so
// IsWindowVisible would be false for every child; the style bit is what the
// ShowWindow calls toggle.
func windowShown(w walk.Window) bool {
	return win.GetWindowLong(w.Handle(), win.GWL_STYLE)&win.WS_VISIBLE != 0
}
