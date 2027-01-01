package ui

import (
	"reflect"
	"strings"
	"testing"
)

// Pure unit tests for the one-click firewall feature. None of them start a
// GUI, spawn netsh, or touch the real firewall.

func TestOneClickRuleNames(t *testing.T) {
	for _, name := range []string{FirewallRuleLAN, FirewallRuleGame} {
		if !strings.HasPrefix(name, "CivLink ") {
			t.Fatalf("rule name %q must carry the CivLink prefix", name)
		}
	}
	if FirewallRuleLAN != "CivLink Civ6 LAN UDP" {
		t.Fatalf("unexpected LAN rule name: %q", FirewallRuleLAN)
	}
	if FirewallRuleGame != "CivLink Civ6 Game" {
		t.Fatalf("unexpected game rule name: %q", FirewallRuleGame)
	}
}

func assertNetshArgs(t *testing.T, got []string, want ...string) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("netsh args mismatch\ngot  %v\nwant %v", got, want)
	}
}

func TestOneClickCommandsUDPOnly(t *testing.T) {
	cmds := oneClickCommands("")
	if len(cmds) != 2 {
		t.Fatalf("without a game exe only the UDP rule should be built, got %d commands", len(cmds))
	}
	// Delete the old same-name rule before adding.
	assertNetshArgs(t, cmds[0], "advfirewall", "firewall", "delete", "rule", "name="+FirewallRuleLAN)
	assertNetshArgs(t, cmds[1], "advfirewall", "firewall", "add", "rule",
		"name="+FirewallRuleLAN, "dir=in", "action=allow", "protocol=UDP",
		"localport="+oneClickUDPPorts, "profile=any", "edge=yes")
	if oneClickUDPPorts != "62056,62900-62999" {
		t.Fatalf("UDP ports changed: %q", oneClickUDPPorts)
	}
}

func TestOneClickCommandsWithGame(t *testing.T) {
	exe := `D:\Games\Civilization VI\CivilizationVI_DX12.exe`
	cmds := oneClickCommands(exe)
	if len(cmds) != 4 {
		t.Fatalf("with a game exe both rule pairs should be built, got %d commands", len(cmds))
	}
	// Each rule follows delete-then-add so stale old rules are replaced.
	assertNetshArgs(t, cmds[2], "advfirewall", "firewall", "delete", "rule", "name="+FirewallRuleGame)
	assertNetshArgs(t, cmds[3], "advfirewall", "firewall", "add", "rule",
		"name="+FirewallRuleGame, "dir=in", "action=allow",
		"program="+exe, "profile=any", "edge=yes")
}

func TestOneClickRevokeCommands(t *testing.T) {
	cmds := oneClickRevokeCommands()
	if len(cmds) != 2 {
		t.Fatalf("revoke must delete both rules, got %d commands", len(cmds))
	}
	assertNetshArgs(t, cmds[0], "advfirewall", "firewall", "delete", "rule", "name="+FirewallRuleLAN)
	assertNetshArgs(t, cmds[1], "advfirewall", "firewall", "delete", "rule", "name="+FirewallRuleGame)
}

func TestParseRuleShown(t *testing.T) {
	zhFound := "规则名称:\tCivLink Civ6 LAN UDP\r\n\r\n确定。"
	enFound := "Ok."
	for _, tt := range []struct {
		code int
		out  string
		want bool
	}{
		{0, zhFound, true},
		{0, enFound, true},
		{0, "", true}, // the exit code is the authoritative signal
		{1, zhFound, false},
		{1, "没有规则与指定条件匹配。", false},
		{1, "No rules match the specified criteria.", false},
		{0, "没有规则与指定条件匹配。", false}, // defensive: exit code lied
		{0, "No rules match the specified criteria.", false},
	} {
		if got := parseRuleShown(tt.code, tt.out); got != tt.want {
			t.Errorf("parseRuleShown(%d, %q) = %v, want %v", tt.code, tt.out, got, tt.want)
		}
	}
}

func TestNetshErrText(t *testing.T) {
	got := netshErrText(1, "请求的操作需要提升。\r\n")
	if !strings.Contains(got, "退出码 1") || !strings.Contains(got, "请求的操作需要提升") {
		t.Fatalf("unexpected netshErrText: %q", got)
	}
	if got := netshErrText(2, "  \r\n  "); got != "退出码 2" {
		t.Fatalf("empty output should fall back to the exit code: %q", got)
	}
}

func TestOneClickEnabled(t *testing.T) {
	for _, tt := range []struct {
		running, checking, idle bool
		want                     bool
	}{
		{false, false, true, true},  // idle: both clickable
		{true, false, true, false},  // an operation is running
		{false, true, true, false},  // the read-only check is running
		{false, false, false, false}, // the app is busy with a session
	} {
		allow, revoke := oneClickEnabled(tt.running, tt.checking, tt.idle)
		if allow != tt.want || revoke != tt.want {
			t.Errorf("oneClickEnabled(%v,%v,%v) = (%v,%v), want (%v,%v)",
				tt.running, tt.checking, tt.idle, allow, revoke, tt.want, tt.want)
		}
	}
}
