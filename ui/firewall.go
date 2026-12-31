package ui

import (
	"civlink/core/inject"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"

	"golang.org/x/sys/windows"
)

type firewallResult struct {
	message string
	command string
	removal bool
}

func parseFirewallPeer(input string) (netip.Addr, error) {
	peer, err := netip.ParseAddr(strings.TrimSpace(input))
	if err != nil || !peer.IsGlobalUnicast() || peer.Is4In6() || peer.Zone() != "" {
		return netip.Addr{}, errors.New("请填写好友的 IP 地址，可请对方在虚拟网络里复制。")
	}
	return peer, nil
}

func inspectFirewall(parent context.Context, sel nicSelection, peer netip.Addr) (firewallResult, error) {
	game, err := inject.FindGame()
	if err != nil {
		return firewallResult{}, errors.New("请先进入文明 VI 的局域网界面，再检查防火墙。")
	}
	resolved, err := resolveNICSelection(sel)
	if err != nil {
		return firewallResult{}, errors.New("所选网卡不可用，请重选后再检查。")
	}
	var alias, local string
	if resolved != nil {
		addr := resolved.IPv4
		if peer.Is6() {
			addr = resolved.IPv6
		}
		if !addr.IsGlobalUnicast() {
			return firewallResult{}, errors.New("所选网卡没有与好友匹配的地址，请检查网络。")
		}
		alias, local = resolved.Adapter.Name, addr.String()
	}
	exe, err := os.Executable()
	if err != nil {
		return firewallResult{}, errors.New("无法定位 CivLink 程序。")
	}
	script := filepath.Join(filepath.Dir(exe), "civlink-firewall.ps1")
	if info, err := os.Stat(script); err != nil || info.IsDir() {
		return firewallResult{}, errors.New("找不到防火墙检查组件，请完整解压 CivLink 发行包。")
	}
	system, err := windows.GetSystemDirectory()
	if err != nil {
		return firewallResult{}, errors.New("找不到 Windows PowerShell。")
	}
	cfg, err := readFirewallGameConfig(game.Exe)
	if err != nil {
		return firewallResult{}, errors.New("无法读取游戏的联机端口，请检查游戏连接配置。")
	}
	query := makeFirewallQuery(script, game, cfg, alias, local, peer)
	chars := utf16.Encode([]rune(query))
	bytes := make([]byte, 2*len(chars))
	for i, c := range chars {
		binary.LittleEndian.PutUint16(bytes[2*i:], c)
	}
	ctx, cancel := context.WithTimeout(parent, 25*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(system, "WindowsPowerShell", "v1.0", "powershell.exe"),
		"-NoLogo", "-NoProfile", "-NonInteractive", "-EncodedCommand", base64.StdEncoding.EncodeToString(bytes))
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	data, err := cmd.Output()
	if err != nil {
		return firewallResult{}, errors.New("无法读取防火墙，请检查 Windows 防火墙服务后重试。")
	}
	var response struct {
		State string
		Plan  struct {
			State, InstallCommand, RemoveCommand string
			SchemaVersion                        int
		}
		Status struct {
			State, LocalRule, ActiveRule                                          string
			ProfileMatchesInterface, InboundRulesDisabled, LocalRuleMergeDisabled bool
			PotentialBlocks                                                       []json.RawMessage
			Profiles                                                              []struct{ Name, Enabled, DefaultInbound string }
			SchemaVersion                                                         int
		}
		Profile string
	}
	if json.Unmarshal(data, &response) != nil {
		return firewallResult{}, errors.New("无法识别防火墙检查结果。")
	}
	switch response.State {
	case "NoPorts":
		return firewallResult{}, errors.New("还未发现游戏联机端口，请先进入游戏的局域网界面。")
	case "NoNetwork":
		return firewallResult{}, errors.New("找不到通往好友的可用网络，请检查网卡或虚拟网络。")
	}
	st := response.Status
	plan := response.Plan
	command := ""
	if plan.SchemaVersion == 1 && plan.State == "Planned" {
		command = plan.InstallCommand
	}
	if st.SchemaVersion != 1 || st.State != "Inspected" {
		return firewallResult{command: command}, errors.New("无法读取规则状态。可在管理员 PowerShell 核查。")
	}
	if !st.ProfileMatchesInterface {
		return firewallResult{}, errors.New("Windows 网络类型已变化，请重新检查。")
	}
	for _, profile := range st.Profiles {
		if profile.Name == response.Profile && profile.Enabled == "False" {
			return firewallResult{message: "当前网络的 Windows 防火墙未启用。"}, nil
		}
	}
	switch {
	case len(st.PotentialBlocks) != 0:
		return firewallResult{}, errors.New("发现可能阻止联机的规则，请联系电脑管理员。")
	case st.InboundRulesDisabled || st.LocalRuleMergeDisabled:
		return firewallResult{}, errors.New("电脑的防火墙策略可能阻止联机，请联系管理员。")
	case st.ActiveRule == "Exact":
		if st.LocalRule == "Exact" && plan.SchemaVersion == 1 && plan.State == "Planned" && plan.RemoveCommand != "" {
			return firewallResult{message: "已有专用放行规则，可复制撤销命令供管理员审核。", command: plan.RemoveCommand, removal: true}, nil
		}
		return firewallResult{message: "已找到适用于这位好友的放行规则。"}, nil
	case st.ActiveRule == "Mismatch" || st.LocalRule == "Mismatch":
		return firewallResult{}, errors.New("已有规则与当前网络不符，请联系管理员核查。")
	default:
		return firewallResult{message: "未找到这位好友的专用放行规则。连不上时可复制修复命令。", command: command}, nil
	}
}

func readFirewallGameConfig(gameExe string) (inject.Config, error) {
	cfg := inject.DefaultConfig()
	data, err := os.ReadFile(inject.ConfigPath(gameExe))
	if errors.Is(err, os.ErrNotExist) {
		return cfg, nil
	}
	if err != nil {
		return cfg, err
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return cfg, err
	}
	if cfg.GamePort == 0 || cfg.DiscoveryPortBase == 0 || cfg.DiscoveryPortBase > 65436 || cfg.BridgeDiscoveryBase > 65436 {
		return cfg, errors.New("invalid game or discovery ports")
	}
	return cfg, nil
}

// Scope the script to one peer and an observed game listener. Splatting keeps
// paths, interface aliases, and the required arrays as separate arguments.
func makeFirewallQuery(script string, game inject.Game, cfg inject.Config, alias, local string, peer netip.Addr) string {
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }
	scope := sha256.Sum256([]byte(peer.String()))
	return fmt.Sprintf(`
[Console]::OutputEncoding = [Text.UTF8Encoding]::new($false)
$ErrorActionPreference = 'Stop'
$alias = %s
$local = %s
$peer = %s
if (!$alias) {
    $source = Find-NetRoute -RemoteIPAddress $peer -ErrorAction SilentlyContinue |
        Where-Object { $_.IPAddress } | Select-Object -First 1
    if (!$source) { '{"state":"NoNetwork"}'; return }
    $alias = $source.InterfaceAlias
    $local = $source.IPAddress
}
$network = Get-NetConnectionProfile -InterfaceAlias $alias -ErrorAction SilentlyContinue | Select-Object -First 1
if (!$network -or !$local) { '{"state":"NoNetwork"}'; return }
$profile = [string]$network.NetworkCategory
if ($profile -eq 'DomainAuthenticated') { $profile = 'Domain' }
$ports = @(Get-NetUDPEndpoint -OwningProcess %d -ErrorAction SilentlyContinue |
    Where-Object { $_.LocalAddress -in @($local, '0.0.0.0', '::') } |
    Select-Object -ExpandProperty LocalPort -Unique)
$base = %d
$override = %d
$discovery = @($ports | Where-Object {
    ($_ -ge $base -and $_ -lt ($base + 100)) -or
    ($override -and $_ -ge $override -and $_ -lt ($override + 100))
})
if (%d -notin $ports -or !$discovery.Count) { '{"state":"NoPorts"}'; return }
$argsForRule = @{
    Feature = 'Game'; Program = %s; Scope = 'peer-%x'; Profile = $profile
    InterfaceAlias = $alias; LocalAddress = @($local); RemoteAddress = @($peer)
    GamePort = %d; DiscoveryBase = $base; DiscoveryPort = $discovery
}
if ($override) { $argsForRule.DiscoveryOverrideBase = $override }
$script = %s
$plan = & $script -Action Plan @argsForRule | ConvertFrom-Json
$status = & $script -Action Status @argsForRule | ConvertFrom-Json
@{ state = 'Checked'; profile = $profile; plan = $plan; status = $status } | ConvertTo-Json -Depth 9
`, quote(alias), quote(local), quote(peer.String()), game.PID, cfg.DiscoveryPortBase,
		cfg.BridgeDiscoveryBase, cfg.GamePort, quote(game.Exe), scope[:8], cfg.GamePort, quote(script))
}
