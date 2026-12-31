// Package inject manages the injciv6 v0.4.1 compatible hook DLL from the
// desktop app: it writes the JSON config next to the game executable and
// invokes the bundled CivLinkInject.exe helper to load or unload hookdll64.dll.
package inject

import (
	"civlink/core/icv6frame"
	"civlink/core/ipc"
	"civlink/core/netx"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	ConfigFile = "injciv6-config.json"
	DLLName    = "hookdll64.dll"
	ToolName   = "CivLinkInject.exe"
)

// Hashes are the shipped SHA-256 values, bound by scripts/build-inject.ps1
// with -ldflags "-X civlink/core/inject.dllSHA=...". An empty value means
// the build is a development build and must not inject.
var (
	dllSHA  string
	toolSHA string
)

// SetPinnedHashes binds the expected hashes at build time (ldflags). It keeps
// the same contract as core/sim.overlaySHA.
func SetPinnedHashes(dll, tool string) {
	dllSHA, toolSHA = dll, tool
}

// maxToolBytes caps how much is read for hashing; both binaries are well
// under this in release builds.
const maxToolBytes = 32 << 20

// BinaryHash returns the expected SHA-256 of the named binary. name must be
// DLLName or ToolName.
func BinaryHash(name string) (string, bool) {
	if len(dllSHA) != 64 || len(toolSHA) != 64 {
		return "", false
	}
	switch name {
	case DLLName:
		return dllSHA, true
	case ToolName:
		return toolSHA, true
	}
	return "", false
}

// VerifyChecksums makes sure the helper files exist and match their expected
// SHA-256 values before the elevated injector loads them into the game.
func (t Tool) VerifyChecksums() error {
	if err := t.Check(); err != nil {
		return err
	}
	for _, file := range []string{t.DLL, t.Injector} {
		want, ok := BinaryHash(filepath.Base(file))
		if !ok {
			return errors.New("此开发构建未绑定注入组件哈希，请使用完整发行包")
		}
		f, err := os.Open(file)
		if err != nil {
			return fmt.Errorf("无法读取注入组件 %s", filepath.Base(file))
		}
		h := sha256.New()
		_, copyErr := io.Copy(h, io.LimitReader(f, maxToolBytes))
		f.Close()
		if copyErr != nil {
			return fmt.Errorf("无法读取注入组件 %s", filepath.Base(file))
		}
		if !strings.EqualFold(hex.EncodeToString(h.Sum(nil)), want) {
			return fmt.Errorf("注入组件 %s 校验失败，已拒绝注入，请重新解压原始发行包", filepath.Base(file))
		}
	}
	return nil
}

// Config mirrors the injciv6 v0.4.1 JSON schema (icv6_config.cpp).
type Config struct {
	Version             int    `json:"version"`
	Role                string `json:"role"`
	Mode                string `json:"mode"`
	HostAddress         string `json:"host_address"`
	HostPort            uint16 `json:"host_port"`
	GamePort            uint16 `json:"game_port"`
	DiscoveryPortBase   uint16 `json:"discovery_port_base"`
	BridgeDiscoveryBase uint16 `json:"bridge_discovery_base,omitempty"`
	EnableP2P           bool   `json:"enable_p2p"`
	EnableEnginePatch   bool   `json:"enable_engine_patch"`
	VlanBroadcastFanout bool   `json:"vlan_broadcast_fanout"`
	MtuClamp1200        bool   `json:"mtu_clamp_1200"`
	LogLevel            int    `json:"log_level"`
	ConfigSeq           uint32 `json:"config_seq"`
	// NIC policy (default auto = no constraint, backward compatible).
	// nic_policy: "auto" | "pinned"; nic_adapter_id: interface GUID; nic_ipv4/nic_ipv6 optional.
	NICPolicy    string `json:"nic_policy,omitempty"`
	NICAdapterID string `json:"nic_adapter_id,omitempty"`
	NICIPv4      string `json:"nic_ipv4,omitempty"`
	NICIPv6      string `json:"nic_ipv6,omitempty"`

	// Cloud relay transport (M4). transport is "local" (default/absent) or
	// "cloud". In cloud mode the DLL connects to the Go broker's ICRL named pipe
	// instead of using LAN/WAN sockets. relay_pipe is the pipe name without the
	// \\.\pipe\ prefix; relay_local_nonce is 32 hex chars; relay_generation is a
	// decimal u64; relay_broker_pid is the Go host process PID.
	Transport       string `json:"transport,omitempty"`
	RelayPipe       string `json:"relay_pipe,omitempty"`
	RelayLocalNonce string `json:"relay_local_nonce,omitempty"`
	RelayGeneration uint64 `json:"relay_generation,omitempty"`
	RelayBrokerPID  uint32 `json:"relay_broker_pid,omitempty"`
}

// CloudParams carries the per-session ICRL values written into a cloud config.
type CloudParams struct {
	Role       string // "host" or "client"
	Pipe       string // pipe name without \\.\pipe\ prefix
	Nonce      string // 32 lowercase hex chars
	Generation uint64
	BrokerPID  uint32
	Patch      bool // enable engine patch
}

// CloudConfig builds an inject.Config for the cloud relay transport. It starts
// from the defaults, forces transport=cloud, disables P2P and LAN discovery, and
// fills the ICRL session fields. NIC policy is applied separately by the caller.
func CloudConfig(p CloudParams) (Config, error) {
	c := DefaultConfig()
	c.Role = p.Role
	c.Transport = "cloud"
	c.EnableP2P = false
	c.EnableEnginePatch = p.Patch
	c.RelayPipe = p.Pipe
	c.RelayLocalNonce = p.Nonce
	c.RelayGeneration = p.Generation
	c.RelayBrokerPID = p.BrokerPID
	// Cloud mode carries discovery over the local pipe.
	c.HostAddress = ""
	c.BridgeDiscoveryBase = 0
	if err := c.Validate(); err != nil {
		return c, err
	}
	return c, nil
}

// IsCloud reports whether the config selects the cloud transport.
func (c Config) IsCloud() bool { return c.Transport == "cloud" }

// Precheck validates everything the injector can check before touching the
// game: the config is valid, the helper binaries match their pinned SHA-256
// values, and (for cloud) the transport fields are present. It does not check
// admin rights or game presence, which the UI reports separately.
func Precheck(tool Tool, cfg Config) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	return tool.VerifyChecksums()
}

// DefaultConfig returns the defaults used by injciv6 v0.4.1.
func DefaultConfig() Config {
	return Config{
		Version:             2,
		Role:                "client",
		Mode:                "auto",
		HostPort:            62056,
		GamePort:            62056,
		DiscoveryPortBase:   62900,
		EnableP2P:           true,
		EnableEnginePatch:   true,
		VlanBroadcastFanout: true,
		LogLevel:            2,
	}
}

// validateDiscoveryPorts checks the four optional client discovery destinations.
func validateDiscoveryPorts(dataPort, base uint16) error {
	last := int(base) + icv6frame.DiscoveryChannels - 1
	if last > 65535 {
		return errors.New("自定义发现端口范围超过 65535")
	}
	if int(dataPort) >= int(base) && int(dataPort) <= last {
		return errors.New("自定义发现端口与数据端口重叠")
	}
	reserved := func(port int) bool {
		return port == netx.GamePort || port >= netx.LobbyPortFirst && port <= netx.LobbyPortLast
	}
	if reserved(int(dataPort)) {
		return fmt.Errorf("数据端口 %d 与游戏端口冲突", dataPort)
	}
	for port := int(base); port <= last; port++ {
		if reserved(port) {
			return fmt.Errorf("自定义发现端口 %d 与游戏端口冲突", port)
		}
	}
	return nil
}

// Validate checks the fields that injciv6's parser would reject.
func (c Config) Validate() error {
	switch c.Role {
	case "host", "client":
	default:
		return errors.New("身份只能是 host 或 client")
	}
	switch c.Mode {
	case "auto", "ipv6", "ipv4", "vlan_broadcast":
	default:
		return errors.New("联机模式无效")
	}
	if c.HostPort == 0 || c.GamePort == 0 || c.DiscoveryPortBase == 0 || c.DiscoveryPortBase > 65535-99 {
		return errors.New("端口配置超出范围")
	}
	if c.BridgeDiscoveryBase != 0 {
		if c.Role != "client" {
			return errors.New("自定义发现端口仅用于客机")
		}
		if err := validateDiscoveryPorts(c.HostPort, c.BridgeDiscoveryBase); err != nil {
			return err
		}
	}
	if c.LogLevel < 0 || c.LogLevel > 3 {
		return errors.New("日志级别应为 0 到 3")
	}
	if len(c.HostAddress) > 255 || strings.ContainsAny(c.HostAddress, "\r\n\t ") {
		return errors.New("房主地址格式无效")
	}
	if err := c.validateNIC(); err != nil {
		return err
	}
	if err := c.validateCloud(); err != nil {
		return err
	}
	return nil
}

// validateCloud checks the cloud transport fields. An empty transport selects direct mode.
func (c Config) validateCloud() error {
	switch c.Transport {
	case "", "local":
		return nil
	case "cloud":
		if strings.TrimSpace(c.RelayPipe) == "" {
			return errors.New("云中继模式缺少管道名")
		}
		if len(c.RelayLocalNonce) != 32 || !isLowerHex(c.RelayLocalNonce) {
			return errors.New("云中继模式的 nonce 须为 32 位小写十六进制")
		}
		if c.RelayGeneration == 0 {
			return errors.New("云中继模式缺少会话世代")
		}
		if c.RelayBrokerPID == 0 {
			return errors.New("云中继模式缺少宿主进程 PID")
		}
		// In cloud mode the DLL must not use LAN/WAN discovery or P2P.
		if c.EnableP2P {
			return errors.New("云中继模式必须关闭 P2P")
		}
		return nil
	default:
		return errors.New("传输方式只能是 local 或 cloud")
	}
}

func isLowerHex(s string) bool {
	for _, r := range s {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
			return false
		}
	}
	return true
}

// validateNIC checks the NIC policy fields. Empty mode means auto.
func (c Config) validateNIC() error {
	switch c.NICPolicy {
	case "", "auto":
		// auto: no constraint; ignore any stray id/addresses.
		return nil
	case "pinned":
		if strings.TrimSpace(c.NICAdapterID) == "" {
			return errors.New("固定网卡模式必须选择网卡")
		}
		if c.NICIPv4 != "" {
			if ap, err := netip.ParseAddr(strings.TrimSpace(c.NICIPv4)); err != nil || !ap.Is4() {
				return errors.New("固定网卡的 IPv4 地址无效")
			}
		}
		if c.NICIPv6 != "" {
			if ap, err := netip.ParseAddr(strings.TrimSpace(c.NICIPv6)); err != nil || !ap.Is6() {
				return errors.New("固定网卡的 IPv6 地址无效")
			}
		}
		return nil
	default:
		return errors.New("网卡策略只能是 auto 或 pinned")
	}
}

// ConfigPath is the same location injciv6 itself uses: the directory of the
// game executable.
func ConfigPath(gameExe string) string {
	return filepath.Join(filepath.Dir(gameExe), ConfigFile)
}

// WriteConfig writes the config atomically so the DLL's watcher never sees a
// half-written file.
func WriteConfig(path string, c Config) error {
	if err := c.Validate(); err != nil {
		return err
	}
	if c.Version == 0 {
		c.Version = 2
	}
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return WriteConfigBytes(path, append(b, '\n'))
}

// WriteConfigBytes atomically writes configuration bytes using a unique
// temporary file in the same directory. Each caller gets its own temp path so
// concurrent writers never share a single ".tmp" name and clobber each other.
// The destination is replaced via rename only after the temp file is fully
// written; if the rename fails the previous file is left intact.
func WriteConfigBytes(path string, b []byte) error {
	return writeConfigBytes(path, b, nil)
}

// ReplaceConfigBytes requires the original snapshot to be unchanged. A nil
// snapshot means the file must still be absent, distinct from an empty file.
func ReplaceConfigBytes(path string, b, original []byte) error {
	digest := RawDigest(original)
	return writeConfigBytes(path, b, func() error {
		current, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			if original == nil {
				return nil
			}
		} else if err != nil {
			return err
		} else if original != nil && RawDigest(current) == digest {
			return nil
		}
		return errors.New("游戏配置已被其他程序修改，请停止联机后重试")
	})
}

// Serialize cooperating processes across the check and rename. An unrelated
// editor can still modify the destination between those two operations.
func replaceOnce(tmp, path string, check func() error) error {
	name, err := windows.UTF16PtrFromString(path + ".lock")
	if err != nil {
		return err
	}
	h, err := windows.CreateFile(name, windows.DELETE, 0, nil, windows.CREATE_NEW, windows.FILE_FLAG_DELETE_ON_CLOSE, 0)
	if err != nil {
		if errors.Is(err, windows.ERROR_FILE_EXISTS) {
			return windows.ERROR_SHARING_VIOLATION
		}
		return err
	}
	defer windows.CloseHandle(h)
	if check != nil {
		if err := check(); err != nil {
			return err
		}
	}
	return os.Rename(tmp, path)
}

func writeConfigBytes(path string, b []byte, check func() error) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	cleanup := func() {
		f.Close()
		os.Remove(tmp)
	}
	if _, err = f.Write(b); err != nil {
		cleanup()
		return err
	}
	if err = f.Sync(); err != nil {
		cleanup()
		return err
	}
	if err = f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	// On Windows, replacing the destination can transiently fail with a sharing
	// violation when another writer (or the DLL's watcher) holds it open during
	// its own rename. Retry a few times before giving up; the destination is
	// only replaced once a rename succeeds, so a persistent failure leaves the
	// old file intact.
	var renameErr error
	for attempt := 0; attempt < 40; attempt++ {
		if renameErr = replaceOnce(tmp, path, check); renameErr == nil {
			return nil
		}
		if !isTransientRenameError(renameErr) {
			break
		}
		time.Sleep(time.Duration(1+attempt) * time.Millisecond)
	}
	os.Remove(tmp)
	return renameErr
}

// isTransientRenameError reports whether a rename failure is a Windows sharing
// violation that a short retry can resolve.
func isTransientRenameError(err error) bool {
	return errors.Is(err, windows.ERROR_ACCESS_DENIED) ||
		errors.Is(err, windows.ERROR_SHARING_VIOLATION) ||
		errors.Is(err, windows.ERROR_LOCK_VIOLATION)
}

// configModeledKeys is the set of top-level JSON keys this package models in
// Config. Any other top-level key the DLL's parser accepts (for example
// debug_block_p2p and debug_drop_direct) is preserved across a rewrite so the
// desktop never silently drops an external config option it does not know.
var configModeledKeys = map[string]bool{
	"version": true, "role": true, "mode": true, "host_address": true,
	"host_port": true, "game_port": true, "discovery_port_base": true,
	"bridge_discovery_base": true, "enable_p2p": true, "enable_engine_patch": true,
	"vlan_broadcast_fanout": true, "mtu_clamp_1200": true, "log_level": true,
	"config_seq": true, "nic_policy": true, "nic_adapter_id": true,
	"nic_ipv4": true, "nic_ipv6": true, "transport": true, "relay_pipe": true,
	"relay_local_nonce": true, "relay_generation": true, "relay_broker_pid": true,
}

// RawDigest returns a stable SHA-256 digest (hex, lower case) of raw config
// bytes, used to detect that an externally modified config no longer matches
// what this session wrote.
func RawDigest(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// ReadConfigRaw returns the raw bytes of the config file at path without any
// decoding, so unmodeled fields and the exact serialized form can be inspected.
func ReadConfigRaw(path string) ([]byte, error) {
	return os.ReadFile(path)
}

// ConfigRawFrom serializes cfg and re-appends any top-level fields that are
// present in oldRaw but not modeled by Config (for example debug_block_p2p and
// debug_drop_direct), so a rewrite preserves the DLL's externally supported
// options instead of silently dropping them. An empty oldRaw yields the plain
// serialization of cfg. The trailing newline matches WriteConfig's output.
func ConfigRawFrom(cfg Config, oldRaw []byte) ([]byte, error) {
	if cfg.Version == 0 {
		cfg.Version = 2
	}
	modeled, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return nil, err
	}
	// Fast path: nothing to preserve.
	if len(oldRaw) == 0 {
		return append(modeled, '\n'), nil
	}
	var old map[string]json.RawMessage
	if err := json.Unmarshal(oldRaw, &old); err != nil {
		return nil, fmt.Errorf("解析现有配置失败: %w", err)
	}
	var fresh map[string]json.RawMessage
	if err := json.Unmarshal(modeled, &fresh); err != nil {
		return nil, err
	}
	for k, v := range old {
		if configModeledKeys[k] {
			continue
		}
		if _, exists := fresh[k]; !exists {
			fresh[k] = v
		}
	}
	out, err := json.MarshalIndent(fresh, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(out, '\n'), nil
}

// ReadConfig loads an existing config on top of the defaults.
func ReadConfig(path string) (Config, error) {
	c := DefaultConfig()
	b, err := os.ReadFile(path)
	if err != nil {
		return c, err
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return DefaultConfig(), err
	}
	return c, nil
}

// Game identifies the running Civilization VI process.
type Game struct {
	PID  uint32
	Exe  string
	Kind string // "DX11" or "DX12"
}

func kindOf(name string) (string, bool) {
	switch strings.ToLower(name) {
	case "civilizationvi.exe":
		return "DX11", true
	case "civilizationvi_dx12.exe":
		return "DX12", true
	}
	return "", false
}

var procQueryFullProcessImageNameW = windows.NewLazySystemDLL("kernel32.dll").NewProc("QueryFullProcessImageNameW")

func fullImagePath(pid uint32) (string, error) {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return "", err
	}
	defer windows.CloseHandle(h)
	buf := make([]uint16, 1024)
	n := uint32(len(buf))
	r, _, e := procQueryFullProcessImageNameW.Call(uintptr(h), 0, uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&n)))
	if r == 0 {
		return "", e
	}
	return windows.UTF16ToString(buf[:n]), nil
}

// FindGame locates a single Civilization VI process and its executable path.
// Multiple instances are rejected so two sessions are never mixed.
func FindGame() (Game, error) {
	h, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return Game{}, err
	}
	defer windows.CloseHandle(h)
	var ent windows.ProcessEntry32
	ent.Size = uint32(unsafe.Sizeof(ent))
	var found []Game
	for err = windows.Process32First(h, &ent); err == nil; err = windows.Process32Next(h, &ent) {
		if kind, ok := kindOf(windows.UTF16ToString(ent.ExeFile[:])); ok {
			found = append(found, Game{PID: ent.ProcessID, Kind: kind})
		}
	}
	if !errors.Is(err, windows.ERROR_NO_MORE_FILES) {
		return Game{}, err
	}
	if len(found) == 0 {
		return Game{}, errors.New("未检测到文明 VI 游戏进程，请先进入游戏主菜单")
	}
	if len(found) > 1 {
		return Game{}, errors.New("存在多个游戏实例，请只保留一局")
	}
	g := found[0]
	exe, serr := fullImagePath(g.PID)
	if serr != nil {
		return Game{}, fmt.Errorf("无法读取游戏路径: %w", serr)
	}
	g.Exe = exe
	return g, nil
}

// Tool holds the helper executables shipped next to CivLink.exe.
type Tool struct {
	Injector string
	DLL      string
}

// Tools resolves the helper paths next to the current application.
func Tools(appExe string) Tool {
	dir := filepath.Dir(appExe)
	return Tool{Injector: filepath.Join(dir, ToolName), DLL: filepath.Join(dir, DLLName)}
}

// Check verifies that both helper files exist.
func (t Tool) Check() error {
	for _, p := range []string{t.Injector, t.DLL} {
		if st, err := os.Stat(p); err != nil || st.IsDir() {
			return fmt.Errorf("缺少注入组件 %s，请完整解压发行包", filepath.Base(p))
		}
	}
	return nil
}

func runTool(ctx context.Context, tool Tool, args ...string) (string, error) {
	if err := tool.VerifyChecksums(); err != nil {
		return "", err
	}
	sub, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(sub, tool.Injector, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	out, err := cmd.CombinedOutput()
	text := strings.TrimSpace(string(out))
	if err != nil {
		if text == "" {
			text = err.Error()
		}
		return text, errors.New(text)
	}
	return text, nil
}

func pidArg(pid uint32) string { return strconv.FormatUint(uint64(pid), 10) }

// Status reports whether hookdll64.dll is loaded in the target process.
func Status(ctx context.Context, tool Tool, pid uint32) (bool, error) {
	out, err := runTool(ctx, tool, "status", pidArg(pid), tool.DLL)
	if err != nil {
		return false, err
	}
	return strings.HasPrefix(out, "LOADED"), nil
}

// preflightNIC checks the selection immediately before injection. The DLL
// repeats the checks at runtime because the interface can disappear later.
func preflightNIC(path string) error {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("读取注入配置失败: %w", err)
	}
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return fmt.Errorf("解析注入配置失败: %w", err)
	}
	if err := cfg.validateNIC(); err != nil {
		return err
	}
	if cfg.Transport != "cloud" && cfg.NICPolicy != "pinned" && cfg.Mode == "ipv6" {
		adapters, err := netx.ListSessionAdapters()
		if err != nil {
			return err
		}
		for _, a := range adapters {
			if ip, ok := a.PrimaryAddr(6); a.Up && ok && ip.IsGlobalUnicast() {
				return nil
			}
		}
		return errors.New("自动模式未找到可用 IPv6 地址，请检查网络或改用局域网")
	}
	if cfg.NICPolicy != "pinned" || cfg.Transport == "cloud" {
		return nil
	}
	nic, err := netx.ResolveNIC(netx.NICSelection{
		Mode: netx.NICModePinned, AdapterID: cfg.NICAdapterID, IPv4: cfg.NICIPv4, IPv6: cfg.NICIPv6,
	})
	if err != nil {
		return err
	}
	return checkFamily(cfg.Mode, nic)
}

func checkFamily(mode string, nic *netx.ResolvedNIC) error {
	if mode == "ipv6" {
		if !nic.HasIPv6() || !nic.IPv6.IsGlobalUnicast() {
			return errors.New("所选网卡没有可用 IPv6 地址")
		}
		return nil
	}
	if !nic.HasIPv4() {
		return errors.New("Native 直连要求所选网卡具有可用 IPv4 地址")
	}
	return nil
}

// Inject loads hookdll64.dll into pid.
func Inject(ctx context.Context, tool Tool, pid uint32) (string, error) {
	exe, err := fullImagePath(pid)
	if err != nil {
		return err.Error(), err
	}
	if err := preflightNIC(ConfigPath(exe)); err != nil {
		return err.Error(), err
	}
	out, err := runTool(ctx, tool, "inject", pidArg(pid), tool.DLL)
	if err != nil {
		return out, err
	}
	if !strings.HasPrefix(out, "INJECT OK") && !strings.HasPrefix(out, "ALREADY LOADED") && !strings.Contains(out, " already=1") {
		return out, errors.New("注入未确认: " + out)
	}
	var reader ipc.StateReader
	defer reader.Close()
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		s, err := reader.Read(pid)
		// A normal cloud/direct start waits in DllInit with no error text until
		// the relay answers Ready (or the game opens its sockets). Only a
		// terminal state or a failure flag makes Inject fail; a still-waiting
		// INIT keeps polling until the deadline.
		if err == nil && s.DllState != ipc.DllInit {
			_, err = HookStatus(s, pid)
			return out, err
		}
		if err == nil && s.DllState == ipc.DllInit && s.LastError != "" && s.Has(ipc.FlagConfigError|ipc.FlagResolveFailed) {
			// The DLL published a terminal configuration error while still in
			// INIT (e.g. Winsock hook install failed): fail fast with its text.
			return out, errors.New(s.LastError)
		}
		select {
		case <-ctx.Done():
			return out, ctx.Err()
		case <-timer.C:
			return out, errors.New("等待游戏组件激活超时，请检查配置和本地管道")
		case <-tick.C:
		}
	}
}

// HookStatus distinguishes an activated DLL waiting for game sockets from a failed channel.
func HookStatus(s *ipc.Snapshot, pid uint32) (bool, error) {
	if !currentDLLVersion(s) || s.PID != pid || time.Since(s.LastUpdate) > 5*time.Second || time.Until(s.LastUpdate) > time.Second {
		return false, errors.New("游戏组件版本、进程或更新时间不匹配，请重启游戏")
	}
	// A running DLL retries DNS and publishes the warning in LastError. A
	// bare failure flag has no warning to display and remains an error.
	unreportedFailure := s.Has(ipc.FlagResolveFailed) && s.LastError == ""
	if !s.Has(ipc.FlagHooksActive) || s.Has(ipc.FlagConfigError) || unreportedFailure || s.NICStatus == ipc.NICStatusFailed || s.DllState < ipc.DllReady || s.DllState > ipc.DllClientActive {
		// A still-waiting cloud relay stays in DllInit with no error text: this
		// is a normal wait, not a failure, so the UI keeps showing the waiting
		// message instead of locking into an error.
		if s.DllState == ipc.DllInit && s.LastError == "" && !s.Has(ipc.FlagConfigError|ipc.FlagResolveFailed) {
			return false, nil
		}
		if s.LastError != "" {
			return false, errors.New(s.LastError)
		}
		return false, errors.New("联机组件尚未激活或配置失败")
	}
	active := s.Has(ipc.FlagGameSocketActive | ipc.FlagLobbyActive | ipc.FlagSearching)
	const modeIPv6 = 1 // ICV6_MODE_IPV6
	if active && s.Mode == modeIPv6 && !s.Has(ipc.FlagIPv6Ready) {
		return false, errors.New("IPv6 伴随套接字尚未就绪，请检查网卡和端口占用")
	}
	return active, nil
}

// Keep in sync with ICV6_DLL_VERSION in fkhook.cpp.
func currentDLLVersion(snapshot *ipc.Snapshot) bool {
	return snapshot != nil && snapshot.DllVersion == (4<<8|2)
}

// Remove asks the DLL to shut down cleanly and unloads it.
func Remove(ctx context.Context, tool Tool, pid uint32) (string, error) {
	out, err := runTool(ctx, tool, "remove", pidArg(pid), tool.DLL)
	if err != nil {
		return out, fmt.Errorf("组件未确认卸载，请重试或重启游戏: %w", err)
	}
	if !strings.HasPrefix(out, "REMOVE OK") {
		return out, errors.New("移除未确认: " + out)
	}
	return out, nil
}
