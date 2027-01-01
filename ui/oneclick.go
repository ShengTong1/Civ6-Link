package ui

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"syscall"
	"unicode"

	"civlink/core/inject"
	"civlink/core/ipc"
)

// One-click firewall allow/revoke (设置/防火墙区域). The rule names follow the
// injciv6 reference (core/winx/firewall.go) but carry the CivLink prefix:
// "CivLink Civ6 LAN UDP" opens the game port and discovery range for inbound
// UDP, "CivLink Civ6 Game" allows the Civ VI executable. Every netsh call runs
// hidden (CREATE_NO_WINDOW) and no UAC prompt is ever raised: when the process
// is not elevated we only print a hint to launch through CivLinkLauncher.exe.

const (
	// FirewallRuleLAN is the inbound UDP rule covering the game port 62056 and
	// the 62900-62999 discovery range.
	FirewallRuleLAN = "CivLink Civ6 LAN UDP"
	// FirewallRuleGame allows the Civ VI executable through inbound.
	FirewallRuleGame = "CivLink Civ6 Game"
	// oneClickUDPPorts mirrors the injected game config defaults.
	oneClickUDPPorts = "62056,62900-62999"

	createNoWindow = 0x08000000
)

func oneClickAdminHint() string {
	return "请通过 CivLinkLauncher.exe 以管理员身份启动后再点一键"
}

// oneClickAdmin reports whether the current process token is elevated.
func oneClickAdmin() bool { return ipc.IsAdmin() }

// oneClickCommands returns the hidden netsh argument lists for the one-click
// allow: the old same-name rule is deleted first, then re-added. The program
// rule is only built when gameExe is known (a running Civ VI process).
func oneClickCommands(gameExe string) [][]string {
	out := [][]string{
		{"advfirewall", "firewall", "delete", "rule", "name=" + FirewallRuleLAN},
		{"advfirewall", "firewall", "add", "rule",
			"name=" + FirewallRuleLAN, "dir=in", "action=allow", "protocol=UDP",
			"localport=" + oneClickUDPPorts, "profile=any", "edge=yes"},
	}
	if gameExe == "" {
		return out
	}
	return append(out,
		[]string{"advfirewall", "firewall", "delete", "rule", "name=" + FirewallRuleGame},
		[]string{"advfirewall", "firewall", "add", "rule",
			"name=" + FirewallRuleGame, "dir=in", "action=allow",
			"program=" + gameExe, "profile=any", "edge=yes"},
	)
}

// oneClickRevokeCommands deletes both CivLink rules.
func oneClickRevokeCommands() [][]string {
	return [][]string{
		{"advfirewall", "firewall", "delete", "rule", "name=" + FirewallRuleLAN},
		{"advfirewall", "firewall", "delete", "rule", "name=" + FirewallRuleGame},
	}
}

// normalizeNoMatchText lowercases s and drops all whitespace so locale wording
// and spacing/line-wrapping differences do not affect recognition.
func normalizeNoMatchText(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return unicode.ToLower(r)
	}, s)
}

// noMatchText reports whether netsh printed its "no rules match" message. It
// accepts both the Windows 10/11 zh-CN wording ("没有与指定标准相匹配的规则。")
// and the legacy wording ("没有规则与指定条件匹配。"), plus the en-US variants
// ("No rules match the specified criteria.", "no rules match", "no rule matches"),
// ignoring case and whitespace differences.
func noMatchText(output string) bool {
	s := normalizeNoMatchText(output)
	for _, marker := range []string{
		"没有与指定标准相匹配的规则", // zh-CN Windows 10/11
		"没有规则与指定条件匹配",   // legacy zh-CN
		"no rules match the specified criteria",
		"no rules match",
		"no rule matches",
	} {
		if strings.Contains(s, normalizeNoMatchText(marker)) {
			return true
		}
	}
	return false
}

// parseRuleShown reports whether "netsh advfirewall firewall show rule" found
// the rule: exit code 0 in both zh-CN and en-US locales, with the no-match
// text as a defensive guard for edge cases.
func parseRuleShown(exitCode int, output string) bool {
	return exitCode == 0 && !noMatchText(output)
}

// netshErrText formats a failed netsh result for the note label: the exit code
// plus the first meaningful output line.
func netshErrText(code int, output string) string {
	line := strings.TrimSpace(output)
	if i := strings.IndexByte(line, '\n'); i >= 0 {
		line = strings.TrimSpace(line[:i])
	}
	if i := strings.IndexByte(line, '\r'); i >= 0 {
		line = strings.TrimSpace(line[:i])
	}
	if line == "" {
		return fmt.Sprintf("退出码 %d", code)
	}
	return fmt.Sprintf("退出码 %d：%s", code, line)
}

// oneClickEnabled decides whether the one-click allow/revoke buttons are
// clickable. Both are disabled while an operation or the read-only check runs,
// and while the app is busy with a session.
func oneClickEnabled(running, checking, idle bool) (allow, revoke bool) {
	ready := !running && !checking && idle
	return ready, ready
}

// hiddenNetsh runs netsh without any console window and captures the combined
// output. A nonzero process exit is reported as (code, output, nil); only a
// start failure (e.g. netsh missing) returns an error.
func hiddenNetsh(ctx context.Context, args ...string) (int, string, error) {
	cmd := exec.CommandContext(ctx, "netsh", args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNoWindow}
	out, err := cmd.CombinedOutput()
	text := strings.TrimSpace(string(out))
	if err == nil {
		return 0, text, nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode(), text, nil
	}
	return 0, text, err
}

// ruleShownResult combines a show-rule netsh result into the existence answer,
// keeping the no-match text guard in case an exit code is misleading.
func ruleShownResult(code int, output string, err error) (bool, error) {
	if err != nil {
		return false, err
	}
	return parseRuleShown(code, output), nil
}

// ruleShown checks a single rule with the read-only show command (no admin
// required, fully hidden).
func ruleShown(ctx context.Context, name string) (bool, error) {
	code, out, err := hiddenNetsh(ctx, "advfirewall", "firewall", "show", "rule", "name="+name)
	return ruleShownResult(code, out, err)
}

// oneClickGameExe resolves the Civ VI executable path for the program rule.
// An empty result means no game process is running.
func oneClickGameExe() string {
	game, err := inject.FindGame()
	if err != nil {
		return ""
	}
	return game.Exe
}

// oneClickAllowRules runs the one-click allow and returns the note text. It
// never raises UAC: without elevation it returns the launcher hint.
func oneClickAllowRules(ctx context.Context, gameExe string) string {
	if !oneClickAdmin() {
		return oneClickAdminHint()
	}
	for _, args := range oneClickCommands(gameExe) {
		code, out, err := hiddenNetsh(ctx, args...)
		if err != nil {
			return "执行 netsh 失败：" + err.Error()
		}
		if args[2] == "add" && code != 0 {
			return "放行失败（" + netshErrText(code, out) + "）。"
		}
	}
	if gameExe != "" {
		return "放行成功：已添加 CivLink 的两条入站规则（UDP 端口与游戏程序）。"
	}
	return "放行成功：已添加 CivLink Civ6 LAN UDP 入站规则（未检测到游戏进程，未添加程序规则）。"
}

// netshRunner runs one hidden netsh invocation and returns its exit code and
// combined output. Tests inject a fake runner to avoid touching the firewall.
type netshRunner func(ctx context.Context, args ...string) (int, string, error)

// showRuleFunc reports whether a named firewall rule currently exists.
type showRuleFunc func(ctx context.Context, name string) (bool, error)

// revokeRulesWith deletes the CivLink rules that exist and returns the note
// text. Rules that are already absent are skipped before deletion so a missing
// game rule (never created when no Civ VI process was running) is not reported
// as a revoke failure. At least one deletion means success; only a real netsh
// error fails the whole revoke.
func revokeRulesWith(ctx context.Context, admin bool, shown showRuleFunc, run netshRunner) string {
	if !admin {
		return oneClickAdminHint()
	}
	removed := false
	for _, name := range []string{FirewallRuleLAN, FirewallRuleGame} {
		exists, err := shown(ctx, name)
		if err != nil {
			return "执行 netsh 失败：" + err.Error()
		}
		if !exists {
			continue
		}
		code, out, err := run(ctx, "advfirewall", "firewall", "delete", "rule", "name="+name)
		if err != nil {
			return "执行 netsh 失败：" + err.Error()
		}
		if code == 0 {
			removed = true
			continue
		}
		if !noMatchText(out) {
			return "撤销失败（" + netshErrText(code, out) + "）。"
		}
	}
	if removed {
		return "已撤销：已删除 CivLink 的放行规则。"
	}
	return "未发现 CivLink 放行规则，无需撤销。"
}

// oneClickRevokeRules deletes the existing CivLink rules and returns the note
// text.
func oneClickRevokeRules(ctx context.Context) string {
	return revokeRulesWith(ctx, oneClickAdmin(), ruleShown, hiddenNetsh)
}

// oneClickAllow is the "一键放行" handler: run the hidden netsh sequence in
// the background and surface the result in the firewall note.
func (a *app) oneClickAllow() {
	p := &a.settings
	if p.oneClick || p.checking {
		return
	}
	if !a.idle() {
		p.firewallNote.SetText("请等待联机操作结束后再操作。")
		return
	}
	p.oneClick = true
	a.render()
	p.firewallNote.SetText("正在放行防火墙…")
	go func() {
		msg := oneClickAllowRules(a.ctx, oneClickGameExe())
		a.post(func() {
			p.oneClick = false
			p.firewallNote.SetText(msg)
			a.refreshOneClickStatus()
			a.render()
		})
	}()
}

// oneClickRevoke is the "一键撤销" handler.
func (a *app) oneClickRevoke() {
	p := &a.settings
	if p.oneClick || p.checking {
		return
	}
	if !a.idle() {
		p.firewallNote.SetText("请等待联机操作结束后再操作。")
		return
	}
	p.oneClick = true
	a.render()
	p.firewallNote.SetText("正在撤销防火墙放行…")
	go func() {
		msg := oneClickRevokeRules(a.ctx)
		a.post(func() {
			p.oneClick = false
			p.firewallNote.SetText(msg)
			a.refreshOneClickStatus()
			a.render()
		})
	}()
}

// refreshOneClickStatus reads both CivLink rules (read-only, no admin) and
// reflects the current state in the one-click row label.
func (a *app) refreshOneClickStatus() {
	p := &a.settings
	if p.statusChecking {
		return
	}
	p.statusChecking = true
	p.oneClickStatus.SetText("状态：检查中…")
	go func() {
		lan, err1 := ruleShown(a.ctx, FirewallRuleLAN)
		game, err2 := ruleShown(a.ctx, FirewallRuleGame)
		a.post(func() {
			p.statusChecking = false
			switch {
			case err1 != nil || err2 != nil:
				p.oneClickStatus.SetText("状态：无法读取（netsh 执行失败）")
			case lan && game:
				p.oneClickStatus.SetText("状态：已放行（UDP 端口 + 游戏程序）")
			case lan:
				p.oneClickStatus.SetText("状态：已放行（仅 UDP 端口）")
			default:
				p.oneClickStatus.SetText("状态：未放行")
			}
		})
	}()
}
