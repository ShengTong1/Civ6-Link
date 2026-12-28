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
