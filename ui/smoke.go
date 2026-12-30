package ui

import (
	"errors"
	"strings"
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
	a.lan.role.SetCurrentIndex(1)
	a.startPlay()
	if a.issue == nil {
		return errors.New("局域网无效请求未被拦截")
	}
	nicIndex := a.nic.table.CurrentIndex()

	// IPv6 tab: host shares an IPv6 address, guest needs a valid IPv6 target.
	if err := a.tabs.SetCurrentIndex(ipv6Tab); err != nil {
		return err
	}
	if !a.usingIPv6() || a.lan.code.Text() != "" || a.nic.table.Visible() {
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
	if err != nil || req.cloud || req.direct.Mode != "ipv6" || req.direct.Role != "client" || req.direct.HostAddress != "2001:db8::1" {
		return errors.New("IPv6 客机请求未使用 ipv6 直连配置")
	}
	a.ipv6.role.SetCurrentIndex(0)
	req, err = a.readRequest()
	if err != nil || req.direct.Mode != "ipv6" || req.direct.Role != "host" {
		return errors.New("IPv6 房主请求未使用 ipv6 直连配置")
	}

	// Cloud tab is unchanged.
	if err := a.tabs.SetCurrentIndex(cloudTab); err != nil {
		return err
	}
	if a.issue != nil || a.cloud.code.Text() != "" || a.stop.Enabled() || a.nic.table.Visible() || a.nic6.table.Visible() {
		return errors.New("切换云中继后残留直连状态")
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
	return nil
}
