package ui

import "errors"

func (a *app) smoke() error {
	if a.tabs.CurrentIndex() != 0 || !a.host() || !a.usingCloud() || a.stop.Enabled() {
		return errors.New("首页的初始状态错误")
	}
	a.admin.SetText("")
	a.startPlay()
	if a.issue == nil {
		return errors.New("未提示缺少开房密钥")
	}
	a.role.SetCurrentIndex(1)
	if a.issue != nil || a.stop.Enabled() {
		return errors.New("切换为客机后仍保留旧操作")
	}
	a.code.SetText("***")
	a.admin.SetText("")
	a.startPlay()
	if a.issue == nil {
		return errors.New("未提示无效邀请")
	}
	a.mode.SetCurrentIndex(1)
	if a.issue != nil || a.code.Text() != "" || a.stop.Enabled() {
		return errors.New("切换联机方式后仍保留旧操作")
	}
	return a.tabs.SetCurrentIndex(1)
}
