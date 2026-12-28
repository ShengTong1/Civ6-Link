package ui

import (
	"civlink/core/inject"
	"civlink/core/ipc"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
)

func (a *app) injectTool() (inject.Tool, error) {
	exe, e := os.Executable()
	if e != nil {
		return inject.Tool{}, e
	}
	return inject.Tools(exe), nil
}

// adminHint is shown before any injection attempt when the process is not
// elevated; the injector cannot load the DLL into another process otherwise.
const adminHint = "当前不是管理员：注入需要管理员权限。请以管理员身份重新运行 CivLink 后再试。"

func injectStatusNote(status string) string {
	if !ipc.IsAdmin() {
		return adminHint + "  " + status
	}
	return status
}

// patchStatusText renders the patch bits and peer list from a live snapshot.
func patchStatusText(s *ipc.Snapshot) (string, string) {
	text, hit, miss := s.PatchSummary()
	state := s.DllStateText()
	prefix := "状态：" + state + "  ·  "
	if s.LastError != "" {
		prefix += "最近错误：" + s.LastError + "  ·  "
	}
	_ = hit
	_ = miss
	peers := "对端：0 位"
	if len(s.Peers) > 0 {
		var b strings.Builder
		fmt.Fprintf(&b, "对端 %d 位：", len(s.Peers))
		for i, p := range s.Peers {
			if i > 0 {
				b.WriteString("；")
			}
			fmt.Fprintf(&b, "%s %s", p.VIP, p.LinkText())
		}
		peers = b.String()
	}
	return prefix + text, peers
}

// refreshInject checks the game process, the helper files and the DLL state.
func (a *app) refreshInject() {
	if !a.ready {
		return
	}
	p := &a.play
	setStatus := func(line, peers string) {
		if p.injectStatus != nil {
			p.injectStatus.SetText(line)
		}
		if p.injectPeers != nil {
			p.injectPeers.SetText(peers)
		}
	}
	g, err := inject.FindGame()
	if err != nil {
		p.injectNote.SetText(injectStatusNote(err.Error()))
		p.injectBtn.SetEnabled(false)
		p.injectRemove.SetEnabled(p.bridgeSession != nil && !p.injecting)
		setStatus("补丁状态：等待游戏启动后读取", "对端：—")
		return
	}
	tool, err := a.injectTool()
	if err == nil {
		// Checksums are verified on every refresh so a tampered helper file
		// disables injection immediately instead of failing at click time.
		err = tool.VerifyChecksums()
	}
	if err != nil {
		p.injectNote.SetText(injectStatusNote(err.Error()))
		p.injectBtn.SetEnabled(false)
		p.injectRemove.SetEnabled(p.bridgeSession != nil && !p.injecting)
		setStatus("补丁状态：注入组件校验失败", "对端：—")
		return
	}
	// Admin notice appears before any attempt: never let the user click
	// through to a failure they could have been told about up front.
	elevated := ipc.IsAdmin()
	if !elevated {
		p.injectNote.SetText(adminHint)
	}
	p.injectBtn.SetEnabled(!p.injecting && p.bridgeSession == nil && elevated)
	p.injectRemove.SetEnabled(!p.injecting && elevated)
	if elevated {
		p.injectNote.SetText(fmt.Sprintf("文明 VI %s · PID %d · 正在读取注入状态…", g.Kind, g.PID))
	}
	go func() {
		ctx, cancel := context.WithTimeout(a.ctx, 5*time.Second)
		defer cancel()
		loaded, serr := inject.Status(ctx, tool, g.PID)
		snap, snapErr := a.reader.Read(g.PID)
		a.post(func() {
			if serr != nil {
				p.injectNote.SetText(injectStatusNote(fmt.Sprintf("文明 VI %s · PID %d · 状态未知", g.Kind, g.PID)))
				return
			}
			state := "未注入"
			if loaded {
				state = "已注入"
			}
			if !elevated {
				p.injectNote.SetText(fmt.Sprintf("%s  (%s · PID %d · %s)", adminHint, g.Kind, g.PID, state))
			} else {
				p.injectNote.SetText(fmt.Sprintf("文明 VI %s · PID %d · %s", g.Kind, g.PID, state))
			}
			if snapErr != nil || snap == nil {
				// No live IPC state yet: keep the old behaviour and say so.
				setStatus("补丁状态：未找到 DLL 状态（未注入或版本过旧）", "对端：等待注入后读取")
				return
			}
			line, peers := patchStatusText(snap)
			setStatus(line, peers)
		})
	}()
}

func (a *app) buildInjectConfig() (inject.Config, error) {
	p := &a.play
	patch := p.injectPatch == nil || p.injectPatch.Checked()
	c, err := directInjectConfig(p.injectRole.CurrentIndex() == 1, p.injectHost.Text(), patch)
	if err != nil {
		return c, err
	}
	// Apply the persisted NIC selection (auto = unchanged).
	applyNICToInjectConfig(&c, a.currentNICSelection())
	if err := c.Validate(); err != nil {
		return c, err
	}
	return c, nil
}

// currentNICSelection loads the persisted NIC selection (auto when absent).
func (a *app) currentNICSelection() nicSelection {
	return loadNICSelection(nicConfigPath())
}

func directInjectConfig(host bool, address string, patch bool) (inject.Config, error) {
	c := inject.DefaultConfig()
	if host {
		c.Role = "host"
		c.HostAddress = ""
	} else {
		c.Role = "client"
		c.HostAddress = strings.TrimSpace(address)
		if c.HostAddress == "" {
			return c, fmt.Errorf("作为客机请填写房主地址")
		}
	}
	c.EnableEnginePatch = patch
	if err := c.Validate(); err != nil {
		return c, err
	}
	return c, nil
}

// injectPrecheck runs the shared gates before touching the game: admin rights,
// game presence, helper checksums and config validity.
func (a *app) injectPrecheck() (inject.Game, inject.Tool, error) {
	p := &a.play
	if p.injecting {
		return inject.Game{}, inject.Tool{}, errors.New("正在处理上一次注入操作")
	}
	if p.bridgeSession != nil {
		return inject.Game{}, inject.Tool{}, errors.New("已有 Bridge 会话，请先移除注入")
	}
	if !ipc.IsAdmin() {
		return inject.Game{}, inject.Tool{}, errors.New(adminHint)
	}
	g, err := inject.FindGame()
	if err != nil {
		return g, inject.Tool{}, err
	}
	tool, err := a.injectTool()
	if err == nil {
		err = tool.VerifyChecksums()
	}
	if err != nil {
		return g, tool, err
	}
	if !a.bridgeEnabled() {
		if _, err := a.buildInjectConfig(); err != nil {
			return g, tool, err
		}
	}
	return g, tool, nil
}

func (a *app) doInject() {
	p := &a.play
	if !ipc.IsAdmin() {
		a.say(adminHint)
		p.injectNote.SetText(adminHint)
		return
	}
	g, tool, err := a.injectPrecheck()
	if err != nil {
		a.say(err.Error())
		a.refreshInject()
		return
	}
	if a.bridgeEnabled() {
		a.doBridgeInject(g, tool)
		return
	}
	cfg, err := a.buildInjectConfig()
	if err != nil {
		a.say(err.Error())
		return
	}
	if err := inject.WriteConfig(inject.ConfigPath(g.Exe), cfg); err != nil {
		a.say("写入注入配置失败：" + err.Error())
		return
	}
	p.injecting = true
	a.updateBridgeControls()
	p.injectBtn.SetEnabled(false)
	p.injectRemove.SetEnabled(false)
	p.injectNote.SetText("正在注入网络组件…")
	go func() {
		ctx, cancel := context.WithTimeout(a.ctx, 30*time.Second)
		defer cancel()
		out, e := inject.Inject(ctx, tool, g.PID)
		a.post(func() {
			p.injecting = false
			a.updateBridgeControls()
			if e != nil {
				a.say("注入失败：" + out)
				a.refreshInject()
				return
			}
			a.say("注入成功。请从游戏的局域网界面联机。")
			a.refreshInject()
		})
	}()
}

func (a *app) doRemove() {
	p := &a.play
	if p.injecting {
		return
	}
	if p.bridgeSession != nil {
		a.stopBridgeInjection()
		return
	}
	if !ipc.IsAdmin() {
		a.say(adminHint)
		return
	}
	g, err := inject.FindGame()
	if err != nil {
		a.say(err.Error())
		return
	}
	tool, err := a.injectTool()
	if err == nil {
		err = tool.VerifyChecksums()
	}
	if err != nil {
		a.say(err.Error())
		return
	}
	p.injecting = true
	a.updateBridgeControls()
	p.injectBtn.SetEnabled(false)
	p.injectRemove.SetEnabled(false)
	p.injectNote.SetText("正在移除注入…")
	go func() {
		ctx, cancel := context.WithTimeout(a.ctx, 30*time.Second)
		defer cancel()
		out, e := inject.Remove(ctx, tool, g.PID)
		a.post(func() {
			p.injecting = false
			a.updateBridgeControls()
			if e != nil {
				a.say("移除失败：" + out)
				a.refreshInject()
				return
			}
			a.say("已移除注入并还原引擎补丁。")
			a.refreshInject()
		})
	}()
}
