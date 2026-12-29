package ui

import (
	"bytes"
	"civlink/core/inject"
	"civlink/core/netx"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
)

type nicSelection struct {
	Mode      string `json:"mode,omitempty"`
	AdapterID string `json:"adapter_id,omitempty"`
	IPv4      string `json:"ipv4,omitempty"`
	IPv6      string `json:"ipv6,omitempty"`
}

func (s nicSelection) IsAuto() bool { return s.Mode == "" || s.Mode == "auto" }

func (s nicSelection) toNICSelection() netx.NICSelection {
	return netx.NICSelection{Mode: s.Mode, AdapterID: s.AdapterID, IPv4: s.IPv4, IPv6: s.IPv6}
}

func nicConfigPath() string {
	base, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(base, "CivLink", "nic.json")
}

func loadNICSelection(path string) (nicSelection, error) {
	var sel nicSelection
	if path == "" {
		return sel, errors.New("找不到网卡设置目录，请检查 Windows 用户配置。")
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return sel, nil
	}
	if err != nil {
		return sel, &playIssue{"无法读取网卡设置，请检查文件权限。", err}
	}
	err = json.Unmarshal(data, &sel)
	if err == nil && bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		err = errors.New("需要一个 JSON 对象")
	}
	if err == nil {
		err = sel.validate()
	}
	if err != nil {
		return nicSelection{}, &playIssue{"网卡设置文件已损坏，请在设置中重选或恢复自动。", err}
	}
	return sel, nil
}

func (s nicSelection) validate() error {
	switch {
	case s.IsAuto() && s.AdapterID == "" && s.IPv4 == "" && s.IPv6 == "":
		return nil
	case s.Mode == netx.NICModePinned && strings.TrimSpace(s.AdapterID) != "":
		for family, value := range map[int]string{4: s.IPv4, 6: s.IPv6} {
			if value == "" {
				continue
			}
			addr, err := netip.ParseAddr(value)
			if err != nil || (family == 4 && !addr.Is4()) || (family == 6 && (!addr.Is6() || addr.Is4In6())) {
				return fmt.Errorf("IPv%d 地址格式无效", family)
			}
		}
		return nil
	default:
		return errors.New("网卡选择格式无效")
	}
}

func saveNICSelection(path string, sel nicSelection) error {
	if path == "" {
		return errors.New("找不到网卡设置目录")
	}
	if err := sel.validate(); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(sel, "", "  ")
	if err != nil {
		return err
	}
	return inject.WriteConfigBytes(path, append(data, '\n'))
}

func applyNICToInjectConfig(cfg *inject.Config, sel nicSelection) {
	if sel.IsAuto() {
		cfg.NICPolicy, cfg.NICAdapterID, cfg.NICIPv4, cfg.NICIPv6 = "", "", "", ""
		return
	}
	cfg.NICPolicy, cfg.NICAdapterID, cfg.NICIPv4, cfg.NICIPv6 = sel.Mode, sel.AdapterID, sel.IPv4, sel.IPv6
}

func resolveNICSelection(sel nicSelection) (*netx.ResolvedNIC, error) {
	if err := sel.validate(); err != nil {
		return nil, err
	}
	if sel.IsAuto() {
		return nil, nil
	}
	return netx.ResolveNIC(sel.toNICSelection())
}

func nicOptionLabel(adapter netx.SessionAdapter) string {
	name := []rune(adapter.Name)
	if len(name) > 23 {
		name = append(name[:22], '…')
	}
	if !adapter.HasUsable() {
		return string(name) + "（不可用）"
	}
	return string(name)
}
