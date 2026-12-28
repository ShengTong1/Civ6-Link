package ui

import (
	"civlink/core/inject"
	"civlink/core/ipc"
	"civlink/core/netx"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/lxn/walk"
	. "github.com/lxn/walk/declarative"
)

// nicSelection is the persisted NIC choice. Empty Mode uses system routing.
type nicSelection struct {
	Mode      string `json:"mode,omitempty"`       // ""|"auto"|"pinned"
	AdapterID string `json:"adapter_id,omitempty"` // interface GUID for pinned
	IPv4      string `json:"ipv4,omitempty"`       // optional explicit source
	IPv6      string `json:"ipv6,omitempty"`       // optional explicit source
}

// IsAuto reports whether the selection imposes no constraint.
func (s nicSelection) IsAuto() bool { return s.Mode == "" || s.Mode == "auto" }

// toNICSelection converts to the core/netx selection for resolution.
func (s nicSelection) toNICSelection() netx.NICSelection {
	return netx.NICSelection{Mode: s.Mode, AdapterID: s.AdapterID, IPv4: s.IPv4, IPv6: s.IPv6}
}

// nicConfigPath returns the persisted NIC selection file.
func nicConfigPath() string {
	base, err := os.UserConfigDir()
	if err != nil {
		base = os.TempDir()
	}
	return filepath.Join(base, "CivLink", "nic.json")
}

// loadNICSelection reads the persisted selection; missing file -> auto.
func loadNICSelection(path string) nicSelection {
	var s nicSelection
	b, err := os.ReadFile(path)
	if err != nil {
		return nicSelection{}
	}
	if err := json.Unmarshal(b, &s); err != nil {
		return nicSelection{}
	}
	return s
}

// saveNICSelection persists the selection atomically.
func saveNICSelection(path string, s nicSelection) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return inject.WriteConfigBytes(path, append(b, '\n'))
}

// applyNICToInjectConfig copies the selection into the DLL config. Auto leaves
// the config untouched (backward compatible).
func applyNICToInjectConfig(c *inject.Config, s nicSelection) {
	if s.IsAuto() {
		c.NICPolicy = ""
		c.NICAdapterID = ""
		c.NICIPv4 = ""
		c.NICIPv6 = ""
		return
	}
	c.NICPolicy = "pinned"
	c.NICAdapterID = s.AdapterID
	c.NICIPv4 = s.IPv4
	c.NICIPv6 = s.IPv6
}

// resolveNICSelection resolves the persisted selection to a ResolvedNIC (nil for
// auto). A pinned failure returns an error the UI surfaces before starting.
func resolveNICSelection(s nicSelection) (*netx.ResolvedNIC, error) {
	if s.IsAuto() {
		return nil, nil
	}
	if strings.TrimSpace(s.AdapterID) == "" {
		return nil, errors.New("固定网卡模式必须选择网卡")
	}
	return netx.ResolveNIC(s.toNICSelection())
}

// nicOptionLabel renders one adapter for the selector: name, description,
// v4/v6 addresses, up state and virtual tag. Virtual adapters are shown but
// marked in the selector.
func nicOptionLabel(a netx.SessionAdapter) string {
	var parts []string
	parts = append(parts, a.Name)
	if a.Desc != "" && a.Desc != a.Name {
		parts = append(parts, "("+a.Desc+")")
	}
	var v4s, v6s []string
	for _, s := range a.Addrs {
		if !s.DADOK || s.Loopback {
			continue
		}
		if s.Addr.Is4() {
			v4s = append(v4s, s.Addr.String())
		} else {
			v6s = append(v6s, s.Addr.String())
		}
	}
	if len(v4s) > 0 {
		parts = append(parts, "v4:"+strings.Join(v4s, ","))
	}
	if len(v6s) > 0 {
		parts = append(parts, "v6:"+strings.Join(v6s, ","))
	}
	if !a.Up {
		parts = append(parts, "[未启用]")
	}
	if a.Virtual {
		tag := "虚拟卡"
		if a.VirtualName != "" {
			tag += ":" + a.VirtualName
		}
		parts = append(parts, "["+tag+"]")
	}
	return strings.Join(parts, " ")
}

// nicStatusText renders the live NIC status from an IPC snapshot for the UI.
func nicStatusText(s *ipc.Snapshot) string {
	if s == nil {
		return "网卡状态：等待注入后读取"
	}
	mode := "自动"
	if s.NICMode == 1 {
		mode = "固定"
	}
	status := "未知"
	switch s.NICStatus {
	case 1:
		status = "已生效"
	case 2:
		status = "失败（已停止托管通道）"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "网卡：%s · %s · if4=%d if6=%d · 丢弃=%d 发送失败=%d 缺元数据=%d",
		mode, status, s.NICIfIndex4, s.NICIfIndex6, s.NICDrops, s.NICSendFail, s.NICNoMeta)
	return b.String()
}

// showNICSettings persists the selected interface for the next direct injection
// or cloud connection. An active cloud session keeps its existing interface.
func (a *app) showNICSettings() {
	path := nicConfigPath()
	if path == "" {
		a.say("无法定位网卡设置目录")
		return
	}
	current := loadNICSelection(path)
	adapters, listErr := netx.ListSessionAdapters()
	labels := []string{"自动（系统路由）"}
	selections := []nicSelection{{}}
	selected := 0
	for _, adapter := range adapters {
		if adapter.ID == "" {
			continue
		}
		sel := nicSelection{Mode: netx.NICModePinned, AdapterID: adapter.ID}
		if !current.IsAuto() && strings.EqualFold(current.AdapterID, adapter.ID) {
			selected = len(labels)
			sel = current
		}
		labels = append(labels, nicOptionLabel(adapter))
		selections = append(selections, sel)
	}
	if !current.IsAuto() && selected == 0 {
		selected = len(labels)
		labels = append(labels, "当前固定网卡不可用")
		selections = append(selections, current)
	}

	var dialog *walk.Dialog
	var combo *walk.ComboBox
	var status *walk.Label
	var save, cancel *walk.PushButton
	statusText := ""
	if listErr != nil {
		statusText = "无法枚举网卡，可切换到自动。"
	}
	window := Dialog{
		AssignTo: &dialog, Title: "联机网卡设置", MinSize: Size{Width: 560},
		DefaultButton: &save, CancelButton: &cancel, Layout: VBox{Spacing: 8},
		Children: []Widget{
			note("设置在下次直连注入或创建、加入云房间时生效。"),
			ComboBox{AssignTo: &combo, Model: labels, CurrentIndex: selected},
			Label{AssignTo: &status, Text: statusText, TextColor: teal},
			bar(HSpacer{},
				PushButton{AssignTo: &cancel, Text: "取消", OnClicked: func() { dialog.Cancel() }},
				PushButton{AssignTo: &save, Text: "保存", OnClicked: func() {
					sel := selections[combo.CurrentIndex()]
					if _, err := resolveNICSelection(sel); err != nil {
						status.SetText(err.Error())
						return
					}
					if err := saveNICSelection(path, sel); err != nil {
						status.SetText("无法保存网卡设置：" + err.Error())
						return
					}
					a.say("网卡设置已保存，下次联机生效。")
					dialog.Accept()
				}}),
		},
	}
	if err := window.Create(a.mw); err != nil {
		a.say("无法打开网卡设置：" + err.Error())
		return
	}
	defer dialog.Dispose()
	dialog.Run()
}
