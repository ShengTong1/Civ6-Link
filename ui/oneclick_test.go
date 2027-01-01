package ui

import (
	"context"
	"errors"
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
		want                    bool
	}{
		{false, false, true, true},   // idle: both clickable
		{true, false, true, false},   // an operation is running
		{false, true, true, false},   // the read-only check is running
		{false, false, false, false}, // the app is busy with a session
	} {
		allow, revoke := oneClickEnabled(tt.running, tt.checking, tt.idle)
		if allow != tt.want || revoke != tt.want {
			t.Errorf("oneClickEnabled(%v,%v,%v) = (%v,%v), want (%v,%v)",
				tt.running, tt.checking, tt.idle, allow, revoke, tt.want, tt.want)
		}
	}
}

func TestNoMatchText(t *testing.T) {
	for _, tt := range []struct {
		name string
		out  string
		want bool
	}{
		{"zh-CN current", "没有与指定标准相匹配的规则。\r\n", true},
		{"zh-CN current spaced", "没有与指定标准\r\n 相匹配的规则。", true},
		{"zh-CN legacy", "没有规则与指定条件匹配。", true},
		{"en-US current", "No rules match the specified criteria.", true},
		{"en-US current mixed case and spaces", "  NO  RULES\tmatch\nThe SPECIFIED   criteria.\r\n", true},
		{"en-US legacy", "No rules match.", true},
		{"en-US legacy singular", "No rule matches.", true},
		{"empty", "", false},
		{"zh-CN elevation error", "请求的操作需要提升。", false},
		{"en-US elevation error", "The requested operation requires elevation.", false},
		{"en-US syntax error", "The syntax of the command is incorrect.", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := noMatchText(tt.out); got != tt.want {
				t.Errorf("noMatchText(%q) = %v, want %v", tt.out, got, tt.want)
			}
		})
	}
}

func TestRuleShownResult(t *testing.T) {
	boom := errors.New("netsh not found")
	if ok, err := ruleShownResult(0, "", boom); ok || !errors.Is(err, boom) {
		t.Fatalf("ruleShownResult start failure = (%v, %v), want (false, %v)", ok, err, boom)
	}
	for _, tt := range []struct {
		name string
		code int
		out  string
		want bool
	}{
		{"zh-CN found", 0, "规则名称:\tCivLink Civ6 LAN UDP\r\n\r\n确定。", true},
		{"en-US found", 0, "Ok.", true},
		{"empty output uses exit code", 0, "", true},
		{"zh-CN current no match despite zero exit", 0, "没有与指定标准相匹配的规则。", false},
		{"en-US current no match despite zero exit", 0, "No rules match the specified criteria.", false},
		{"zh-CN missing", 1, "没有与指定标准相匹配的规则。", false},
		{"en-US missing", 1, "No rules match the specified criteria.", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ruleShownResult(tt.code, tt.out, nil)
			if err != nil {
				t.Fatalf("ruleShownResult unexpected error: %v", err)
			}
			if got != tt.want {
				t.Errorf("ruleShownResult(%d, %q) = %v, want %v", tt.code, tt.out, got, tt.want)
			}
		})
	}
}

type fakeShow struct {
	exists bool
	err    error
}

type fakeDelete struct {
	code int
	out  string
	err  error
}

func TestRevokeRulesWith(t *testing.T) {
	showErr := errors.New("show failed")
	deleteErr := errors.New("netsh start failed")
	zhNoMatch := "没有与指定标准相匹配的规则。\r\n"
	enNoMatch := "No rules match the specified criteria.\r\n"
	both := []string{FirewallRuleLAN, FirewallRuleGame}
	for _, tt := range []struct {
		name        string
		admin       bool
		shown       map[string]fakeShow
		deletes     map[string]fakeDelete
		want        string
		wantShown   []string
		wantDeleted []string
	}{
		{
			name:  "not elevated",
			admin: false,
			want:  oneClickAdminHint(),
		},
		{
			name:      "both rules absent skips deletion",
			admin:     true,
			want:      "未发现 CivLink 放行规则，无需撤销。",
			wantShown: both,
		},
		{
			name:        "only LAN rule exists deletes it and succeeds",
			admin:       true,
			shown:       map[string]fakeShow{FirewallRuleLAN: {exists: true}},
			want:        "已撤销：已删除 CivLink 的放行规则。",
			wantShown:   both,
			wantDeleted: []string{FirewallRuleLAN},
		},
		{
			name:        "only game rule exists deletes it and succeeds",
			admin:       true,
			shown:       map[string]fakeShow{FirewallRuleGame: {exists: true}},
			want:        "已撤销：已删除 CivLink 的放行规则。",
			wantShown:   both,
			wantDeleted: []string{FirewallRuleGame},
		},
		{
			name:        "both rules exist deletes both",
			admin:       true,
			shown:       map[string]fakeShow{FirewallRuleLAN: {exists: true}, FirewallRuleGame: {exists: true}},
			want:        "已撤销：已删除 CivLink 的放行规则。",
			wantShown:   both,
			wantDeleted: both,
		},
		{
			name:        "single rule delete zh-CN no-match is not a failure",
			admin:       true,
			shown:       map[string]fakeShow{FirewallRuleLAN: {exists: true}},
			deletes:     map[string]fakeDelete{FirewallRuleLAN: {code: 1, out: zhNoMatch}},
			want:        "未发现 CivLink 放行规则，无需撤销。",
			wantShown:   both,
			wantDeleted: []string{FirewallRuleLAN},
		},
		{
			name:        "race on second rule en-US no-match still succeeds",
			admin:       true,
			shown:       map[string]fakeShow{FirewallRuleLAN: {exists: true}, FirewallRuleGame: {exists: true}},
			deletes:     map[string]fakeDelete{FirewallRuleGame: {code: 1, out: enNoMatch}},
			want:        "已撤销：已删除 CivLink 的放行规则。",
			wantShown:   both,
			wantDeleted: both,
		},
		{
			name:        "real zh-CN failure reports exit code and first line",
			admin:       true,
			shown:       map[string]fakeShow{FirewallRuleLAN: {exists: true}},
			deletes:     map[string]fakeDelete{FirewallRuleLAN: {code: 1, out: "请求的操作需要提升。\r\n"}},
			want:        "撤销失败（退出码 1：请求的操作需要提升。）。",
			wantShown:   []string{FirewallRuleLAN},
			wantDeleted: []string{FirewallRuleLAN},
		},
		{
			name:        "real en-US failure reports only first output line",
			admin:       true,
			shown:       map[string]fakeShow{FirewallRuleLAN: {exists: true}},
			deletes:     map[string]fakeDelete{FirewallRuleLAN: {code: 5, out: "The requested operation requires elevation.\r\nsecond line\r\n"}},
			want:        "撤销失败（退出码 5：The requested operation requires elevation.）。",
			wantShown:   []string{FirewallRuleLAN},
			wantDeleted: []string{FirewallRuleLAN},
		},
		{
			name:      "show start failure aborts without deletion",
			admin:     true,
			shown:     map[string]fakeShow{FirewallRuleLAN: {err: showErr}},
			want:      "执行 netsh 失败：show failed",
			wantShown: []string{FirewallRuleLAN},
		},
		{
			name:        "delete start failure aborts",
			admin:       true,
			shown:       map[string]fakeShow{FirewallRuleLAN: {exists: true}},
			deletes:     map[string]fakeDelete{FirewallRuleLAN: {err: deleteErr}},
			want:        "执行 netsh 失败：netsh start failed",
			wantShown:   []string{FirewallRuleLAN},
			wantDeleted: []string{FirewallRuleLAN},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var shownCalls, deletedCalls []string
			shown := func(ctx context.Context, name string) (bool, error) {
				shownCalls = append(shownCalls, name)
				r := tt.shown[name]
				return r.exists, r.err
			}
			run := func(ctx context.Context, args ...string) (int, string, error) {
				if len(args) != 5 || args[0] != "advfirewall" || args[1] != "firewall" ||
					args[2] != "delete" || args[3] != "rule" || !strings.HasPrefix(args[4], "name=") {
					t.Fatalf("unexpected netsh args: %v", args)
				}
				name := strings.TrimPrefix(args[4], "name=")
				deletedCalls = append(deletedCalls, name)
				r := tt.deletes[name]
				return r.code, r.out, r.err
			}
			got := revokeRulesWith(context.Background(), tt.admin, showRuleFunc(shown), netshRunner(run))
			if got != tt.want {
				t.Errorf("revokeRulesWith() = %q, want %q", got, tt.want)
			}
			if !reflect.DeepEqual(shownCalls, tt.wantShown) {
				t.Errorf("shown calls = %v, want %v", shownCalls, tt.wantShown)
			}
			if !reflect.DeepEqual(deletedCalls, tt.wantDeleted) {
				t.Errorf("delete calls = %v, want %v", deletedCalls, tt.wantDeleted)
			}
		})
	}
}
