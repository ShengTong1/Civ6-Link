package ui

import (
	"errors"
	"strings"
)

func (a *app) smoke() error {
	if a.tabs.CurrentIndex() != lanTab || !a.host() || a.usingCloud() || a.stop.Enabled() {
		return errors.New("局域网首页初始状态错误")
	}
	if a.lan.code.Text() != a.nic.address || a.lan.copy.Enabled() != (a.nic.address != "") {
		return errors.New("局域网房主地址未在启动前显示")
	}
	a.lan.role.SetCurrentIndex(1)
	a.startPlay()
	if a.issue == nil {
		return errors.New("局域网无效请求未被拦截")
	}
	nicIndex := a.nic.combo.CurrentIndex()
	if err := a.tabs.SetCurrentIndex(cloudTab); err != nil {
		return err
	}
	if a.issue != nil || a.cloud.code.Text() != "" || a.stop.Enabled() || a.nic.combo.Visible() {
		return errors.New("切换云中继后残留局域网状态")
	}
	a.cloud.admin.SetText("")
	a.startPlay()
	if a.issue == nil {
		return errors.New("未提示缺少开房密钥")
	}
	// Inspect a valid cloud start request without sending any traffic.
	a.cloud.admin.SetText(strings.Repeat("a", 64))
	req, err := a.readRequest()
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
	if a.issue != nil || a.lan.code.Text() != "" || a.nic.combo.CurrentIndex() != nicIndex {
		return errors.New("切回局域网时未清除临时数据或恢复网卡偏好")
	}
	return nil
}
