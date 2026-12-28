package inject

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDefaultConfigValid(t *testing.T) {
	c := DefaultConfig()
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	if c.Role != "client" || c.Mode != "auto" || c.HostPort != 62056 || c.GamePort != 62056 || c.DiscoveryPortBase != 62900 {
		t.Fatalf("unexpected defaults: %+v", c)
	}
	if !c.EnableEnginePatch || !c.EnableP2P || !c.VlanBroadcastFanout {
		t.Fatalf("defaults must enable patch/p2p/fanout: %+v", c)
	}
}

func TestConfigRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ConfigFile)
	c := DefaultConfig()
	c.Role = "host"
	c.Mode = "ipv6"
	c.HostAddress = "2001:db8::1"
	c.EnableEnginePatch = false
	c.ConfigSeq = 7
	if err := WriteConfig(path, c); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Keys injected by the parser must be present for the DLL.
	var raw map[string]any
	if err := json.Unmarshal(b, &raw); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"version", "role", "mode", "host_address", "host_port", "game_port", "discovery_port_base", "enable_p2p", "enable_engine_patch", "vlan_broadcast_fanout", "log_level"} {
		if _, ok := raw[k]; !ok {
			t.Fatalf("missing key %q in %s", k, b)
		}
	}
	got, err := ReadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.Role != "host" || got.Mode != "ipv6" || got.HostAddress != "2001:db8::1" || got.EnableEnginePatch || got.ConfigSeq != 7 {
		t.Fatalf("roundtrip mismatch: %+v", got)
	}
}

func TestValidateRejectsBadConfig(t *testing.T) {
	bad := []Config{
		func() Config { c := DefaultConfig(); c.Role = "server"; return c }(),
		func() Config { c := DefaultConfig(); c.Mode = "vlan"; return c }(),
		func() Config { c := DefaultConfig(); c.HostPort = 0; return c }(),
		func() Config { c := DefaultConfig(); c.DiscoveryPortBase = 65500; return c }(),
		func() Config { c := DefaultConfig(); c.LogLevel = 4; return c }(),
		func() Config { c := DefaultConfig(); c.HostAddress = "1.2.3.4 ; calc"; return c }(),
	}
	for _, c := range bad {
		if err := c.Validate(); err == nil {
			t.Fatalf("expected validation error for %+v", c)
		}
	}
	if err := WriteConfig(filepath.Join(t.TempDir(), ConfigFile), bad[0]); err == nil {
		t.Fatal("WriteConfig must validate")
	}
}

func TestConfigPathIsGameDirectory(t *testing.T) {
	game := filepath.Join("C:\\Games", "Civilization VI", "Base", "Binaries", "Win64Steam", "CivilizationVI_DX12.exe")
	got := ConfigPath(game)
	if filepath.Base(got) != ConfigFile || filepath.Base(filepath.Dir(got)) != "Win64Steam" {
		t.Fatalf("unexpected config path: %s", got)
	}
}

func TestToolsNextToApp(t *testing.T) {
	app := filepath.Join("C:\\Apps", "CivLink", "CivLink.exe")
	tool := Tools(app)
	if filepath.Base(tool.Injector) != ToolName || filepath.Base(tool.DLL) != DLLName {
		t.Fatalf("unexpected tool paths: %+v", tool)
	}
	if !strings.Contains(tool.Injector, "CivLink") {
		t.Fatalf("unexpected tool path: %s", tool.Injector)
	}
}

func sha256File(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// Write a pair of fake helper files and pin their real hashes, then prove
// that a mismatch in either file is refused before the injector can run.
func TestVerifyChecksumsRejectsMismatch(t *testing.T) {
	dir := t.TempDir()
	dll := filepath.Join(dir, DLLName)
	exe := filepath.Join(dir, ToolName)
	if err := os.WriteFile(dll, []byte("fake hook dll bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(exe, []byte("fake injector bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	tool := Tool{Injector: exe, DLL: dll}
	if err := tool.VerifyChecksums(); err == nil {
		t.Fatal("unpinned development build must not pass verification")
	}
	oldDLL, oldTool := dllSHA, toolSHA
	defer func() { dllSHA, toolSHA = oldDLL, oldTool }()
	SetPinnedHashes(sha256File(t, dll), sha256File(t, exe))
	if err := tool.VerifyChecksums(); err != nil {
		t.Fatalf("matching hashes rejected: %v", err)
	}
	// Uppercase digest must be accepted (release manifest uses upper case).
	SetPinnedHashes(strings.ToUpper(sha256File(t, dll)), sha256File(t, exe))
	if err := tool.VerifyChecksums(); err != nil {
		t.Fatalf("uppercase hash rejected: %v", err)
	}
	// Simulate tampering with the DLL only.
	if err := os.WriteFile(dll, []byte("tampered hook dll bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	SetPinnedHashes(strings.Repeat("0", 64), sha256File(t, exe))
	if err := tool.VerifyChecksums(); err == nil || !strings.Contains(err.Error(), DLLName) || !strings.Contains(err.Error(), "校验失败") {
		t.Fatalf("tampered DLL accepted: %v", err)
	}
	// Tamper with the injector only.
	if err := os.WriteFile(dll, []byte("fake hook dll bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	SetPinnedHashes(sha256File(t, dll), strings.Repeat("0", 64))
	if err := tool.VerifyChecksums(); err == nil || !strings.Contains(err.Error(), ToolName) || !strings.Contains(err.Error(), "校验失败") {
		t.Fatalf("tampered injector accepted: %v", err)
	}
	// Missing file keeps the existing "missing component" error.
	os.Remove(exe)
	SetPinnedHashes(sha256File(t, dll), oldTool)
	if err := tool.VerifyChecksums(); err == nil || !strings.Contains(err.Error(), "缺少注入组件") {
		t.Fatalf("missing component accepted: %v", err)
	}
}

func TestInjectionRefusedWhenChecksumMismatch(t *testing.T) {
	dir := t.TempDir()
	dll := filepath.Join(dir, DLLName)
	exe := filepath.Join(dir, ToolName)
	os.WriteFile(dll, []byte("dll"), 0o600)
	os.WriteFile(exe, []byte("exe"), 0o600)
	tool := Tool{Injector: exe, DLL: dll}
	oldDLL, oldTool := dllSHA, toolSHA
	defer func() { dllSHA, toolSHA = oldDLL, oldTool }()
	SetPinnedHashes(strings.Repeat("a", 64), strings.Repeat("b", 64))
	// A valid target PID is irrelevant: the guard must stop the call before
	// the helper is executed, so no process is touched.
	if _, err := Inject(context.Background(), tool, uint32(os.Getpid())); err == nil || !strings.Contains(err.Error(), "校验失败") {
		t.Fatalf("Inject did not refuse mismatched binaries: %v", err)
	}
	if _, err := Remove(context.Background(), tool, uint32(os.Getpid())); err == nil || !strings.Contains(err.Error(), "校验失败") {
		t.Fatalf("Remove did not refuse mismatched binaries: %v", err)
	}
	if _, err := Status(context.Background(), tool, uint32(os.Getpid())); err == nil || !strings.Contains(err.Error(), "校验失败") {
		t.Fatalf("Status did not refuse mismatched binaries: %v", err)
	}
}

// TestNICPolicyConfig：网卡策略默认 auto 且序列化兼容；pinned 校验地址与网卡。
func TestNICPolicyConfig(t *testing.T) {
	// 默认 auto：字段为空、可校验、序列化后不出现 pinned 键。
	c := DefaultConfig()
	if c.NICPolicy != "" || c.NICAdapterID != "" {
		t.Fatalf("defaults must be auto/empty: %+v", c)
	}
	if err := c.Validate(); err != nil {
		t.Fatalf("default config must validate: %v", err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, ConfigFile)
	if err := WriteConfig(path, c); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	if strings.Contains(string(b), "nic_policy") {
		t.Fatalf("auto config should omit nic_policy key: %s", b)
	}

	// pinned 合法：GUID + 有效地址。
	pc := DefaultConfig()
	pc.NICPolicy = "pinned"
	pc.NICAdapterID = "{ABCD-1234}"
	pc.NICIPv4 = "192.168.1.10"
	pc.NICIPv6 = "fe80::1"
	if err := pc.Validate(); err != nil {
		t.Fatalf("valid pinned config rejected: %v", err)
	}
	if err := WriteConfig(path, pc); err != nil {
		t.Fatal(err)
	}
	got, err := ReadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.NICPolicy != "pinned" || got.NICAdapterID != "{ABCD-1234}" || got.NICIPv4 != "192.168.1.10" || got.NICIPv6 != "fe80::1" {
		t.Fatalf("nic roundtrip mismatch: %+v", got)
	}

	// pinned 但缺网卡 -> 拒绝。
	bad := DefaultConfig()
	bad.NICPolicy = "pinned"
	if err := bad.Validate(); err == nil {
		t.Fatal("pinned without adapter must fail")
	}
	// 非法地址族 -> 拒绝。
	bad2 := DefaultConfig()
	bad2.NICPolicy = "pinned"
	bad2.NICAdapterID = "{X}"
	bad2.NICIPv4 = "fe80::1"
	if err := bad2.Validate(); err == nil {
		t.Fatal("pinned with IPv6 in nic_ipv4 must fail")
	}
	// 未知模式 -> 拒绝。
	bad3 := DefaultConfig()
	bad3.NICPolicy = "weird"
	if err := bad3.Validate(); err == nil {
		t.Fatal("unknown nic_policy must fail")
	}
}

// TestCloudConfig：云中继配置构造、校验、序列化与旧配置兼容。
func TestCloudConfig(t *testing.T) {
	p := CloudParams{
		Role: "host", Pipe: "civlink-abc123", Nonce: strings.Repeat("a", 32),
		Generation: 5, BrokerPID: 4242, Patch: true,
	}
	c, err := CloudConfig(p)
	if err != nil {
		t.Fatalf("CloudConfig: %v", err)
	}
	if !c.IsCloud() || c.EnableP2P || c.Role != "host" || c.RelayPipe != p.Pipe ||
		c.RelayLocalNonce != p.Nonce || c.RelayGeneration != 5 || c.RelayBrokerPID != 4242 {
		t.Fatalf("cloud config mismatch: %+v", c)
	}
	if c.HostAddress != "" || c.BridgeDiscoveryBase != 0 {
		t.Fatalf("cloud config must not carry host/bridge fields: %+v", c)
	}
	// Round-trip through JSON.
	dir := t.TempDir()
	path := filepath.Join(dir, ConfigFile)
	if err := WriteConfig(path, c); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	for _, k := range []string{"transport", "relay_pipe", "relay_local_nonce", "relay_generation", "relay_broker_pid"} {
		if !strings.Contains(string(b), k) {
			t.Fatalf("missing cloud key %q in %s", k, b)
		}
	}
	got, err := ReadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if !got.IsCloud() || got.RelayPipe != p.Pipe || got.RelayGeneration != 5 {
		t.Fatalf("cloud roundtrip mismatch: %+v", got)
	}

	// Legacy config (no transport) stays local and valid.
	legacy := DefaultConfig()
	if legacy.IsCloud() {
		t.Fatal("default config must not be cloud")
	}
	if err := legacy.Validate(); err != nil {
		t.Fatalf("legacy config must validate: %v", err)
	}
}

func TestCloudConfigRejectsBad(t *testing.T) {
	base := func() CloudParams {
		return CloudParams{Role: "client", Pipe: "p", Nonce: strings.Repeat("0", 32), Generation: 1, BrokerPID: 1}
	}
	cases := map[string]func(*CloudParams){
		"empty pipe":     func(p *CloudParams) { p.Pipe = "" },
		"short nonce":    func(p *CloudParams) { p.Nonce = "abc" },
		"upper nonce":    func(p *CloudParams) { p.Nonce = strings.Repeat("A", 32) },
		"zero gen":       func(p *CloudParams) { p.Generation = 0 },
		"zero pid":       func(p *CloudParams) { p.BrokerPID = 0 },
		"bad role":       func(p *CloudParams) { p.Role = "server" },
	}
	for name, mut := range cases {
		p := base()
		mut(&p)
		if _, err := CloudConfig(p); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// Cloud with P2P enabled must be rejected by Validate.
	c := DefaultConfig()
	c.Transport = "cloud"
	c.EnableP2P = true
	c.RelayPipe = "p"
	c.RelayLocalNonce = strings.Repeat("0", 32)
	c.RelayGeneration = 1
	c.RelayBrokerPID = 1
	if err := c.Validate(); err == nil {
		t.Fatal("cloud with P2P must fail validation")
	}
	// Unknown transport rejected.
	c2 := DefaultConfig()
	c2.Transport = "weird"
	if err := c2.Validate(); err == nil {
		t.Fatal("unknown transport must fail")
	}
}

// TestPrecheck：预检拒绝无效配置与未绑定哈希的组件。
func TestPrecheck(t *testing.T) {
	dir := t.TempDir()
	dll := filepath.Join(dir, DLLName)
	exe := filepath.Join(dir, ToolName)
	os.WriteFile(dll, []byte("dll"), 0o600)
	os.WriteFile(exe, []byte("exe"), 0o600)
	tool := Tool{Injector: exe, DLL: dll}
	oldDLL, oldTool := dllSHA, toolSHA
	defer func() { dllSHA, toolSHA = oldDLL, oldTool }()

	cfg, err := CloudConfig(CloudParams{Role: "client", Pipe: "p", Nonce: strings.Repeat("a", 32), Generation: 1, BrokerPID: 1})
	if err != nil {
		t.Fatal(err)
	}
	// Unpinned development build must fail precheck.
	if err := Precheck(tool, cfg); err == nil {
		t.Fatal("unpinned build passed precheck")
	}
	SetPinnedHashes(sha256File(t, dll), sha256File(t, exe))
	if err := Precheck(tool, cfg); err != nil {
		t.Fatalf("valid cloud config rejected: %v", err)
	}
	// Invalid config fails even with matching hashes.
	bad := cfg
	bad.RelayLocalNonce = "xyz"
	if err := Precheck(tool, bad); err == nil {
		t.Fatal("invalid config passed precheck")
	}
}


