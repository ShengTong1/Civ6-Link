package ui

import (
	"strconv"
	"strings"

	"github.com/lxn/walk"
	. "github.com/lxn/walk/declarative"
)

func (a *app) showBridgeSettings() {
	path, err := bridgeSettingsPath()
	if err != nil {
		a.say(err.Error())
		return
	}
	settings, err := readBridgeSettings(path)
	statusText := ""
	if err != nil {
		statusText = err.Error()
		settings = defaultBridgeSettings()
	}

	var dlg *walk.Dialog
	var relay, token, stun *walk.LineEdit
	var status *walk.Label
	var save, cancel *walk.PushButton
	tokenText := ""
	if settings.RelayToken != 0 {
		tokenText = strconv.FormatUint(settings.RelayToken, 10)
	}

	persist := func(s bridgeSettings) {
		if err := writeBridgeSettings(path, s); err != nil {
			status.SetText("无法保存 Bridge 设置：" + err.Error())
			return
		}
		a.play.bridgeInvite.SetText("")
		a.updateBridgeControls()
		a.say("已保存 Bridge 中继设置。房主请重新生成邀请。")
		dlg.Accept()
	}
	window := Dialog{
		AssignTo: &dlg, Title: "Bridge 中继设置", MinSize: Size{Width: 520},
		DefaultButton: &save, CancelButton: &cancel, Layout: VBox{Spacing: 8},
		Children: []Widget{
			note("房主生成邀请时使用这些设置。客机会使用邀请里的服务器设置。"),
			Label{Text: "中继地址（主机名或 IP 加 UDP 端口）"},
			LineEdit{AssignTo: &relay, Text: settings.RelayAddr, MaxLength: maxBridgeEndpoint},
			Label{Text: "中继 token（服务端 CIVLINK_RELAY_TOKEN）"},
			LineEdit{AssignTo: &token, Text: tokenText, PasswordMode: true},
			Label{Text: "STUN 服务器（用逗号或空格分隔，留空则跳过 STUN）"},
			LineEdit{AssignTo: &stun, Text: strings.Join(settings.STUNServers, ", ")},
			Label{AssignTo: &status, Text: statusText, TextColor: teal},
			bar(PushButton{Text: "恢复默认", OnClicked: func() { persist(defaultBridgeSettings()) }},
				HSpacer{},
				PushButton{AssignTo: &cancel, Text: "取消", OnClicked: func() { dlg.Cancel() }},
				PushButton{AssignTo: &save, Text: "保存", OnClicked: func() {
					s, err := parseBridgeSettings(relay.Text(), token.Text(), stun.Text())
					if err != nil {
						status.SetText(err.Error())
						return
					}
					persist(s)
				}}),
		},
	}
	if err := window.Create(a.mw); err != nil {
		a.say("无法打开 Bridge 中继设置。")
		return
	}
	defer dlg.Dispose()
	dlg.Run()
}
