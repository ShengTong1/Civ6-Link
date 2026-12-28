package ui

import (
	"civlink/core/inject"
	"context"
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

// refreshInject checks the game process and whether our DLL is loaded.
func (a *app) refreshInject() {
	if !a.ready {
		return
	}
	p := &a.play
	g, err := inject.FindGame()
	if err != nil {
		p.injectNote.SetText(err.Error())
		p.injectBtn.SetEnabled(false)
		p.injectRemove.SetEnabled(false)
		return
	}
	tool, err := a.injectTool()
	if err == nil {
		err = tool.Check()
	}
	if err != nil {
		p.injectNote.SetText(err.Error())
		p.injectBtn.SetEnabled(false)
		p.injectRemove.SetEnabled(false)
		return
	}
	p.injectBtn.SetEnabled(!p.injecting)
	p.injectRemove.SetEnabled(!p.injecting)
	p.injectNote.SetText(fmt.Sprintf("文明 VI %s · PID %d · 正在读取注入状态…", g.Kind, g.PID))
	go func() {
		ctx, cancel := context.WithTimeout(a.ctx, 5*time.Second)
		defer cancel()
		loaded, serr := inject.Status(ctx, tool, g.PID)
		a.post(func() {
			if serr != nil {
				p.injectNote.SetText(fmt.Sprintf("文明 VI %s · PID %d · 状态未知", g.Kind, g.PID))
				return
			}
			state := "未注入"
			if loaded {
				state = "已注入"
			}
			p.injectNote.SetText(fmt.Sprintf("文明 VI %s · PID %d · %s", g.Kind, g.PID, state))
		})
	}()
}

func (a *app) buildInjectConfig() (inject.Config, error) {
	p := &a.play
	c := inject.DefaultConfig()
	if p.injectRole.CurrentIndex() == 1 {
		c.Role = "host"
		c.HostAddress = ""
	} else {
		c.Role = "client"
		c.HostAddress = strings.TrimSpace(p.injectHost.Text())
		if c.HostAddress == "" {
			return c, fmt.Errorf("作为客机请填写房主地址")
		}
	}
	if p.injectPatch != nil {
		c.EnableEnginePatch = p.injectPatch.Checked()
	}
	if err := c.Validate(); err != nil {
		return c, err
	}
	return c, nil
}

func (a *app) doInject() {
	p := &a.play
	if p.injecting {
		return
	}
	g, err := inject.FindGame()
	if err != nil {
		a.say(err.Error())
		return
	}
	tool, err := a.injectTool()
	if err == nil {
		err = tool.Check()
	}
	if err != nil {
		a.say(err.Error())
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
	p.injectBtn.SetEnabled(false)
	p.injectRemove.SetEnabled(false)
	p.injectNote.SetText("正在注入网络组件…")
	go func() {
		ctx, cancel := context.WithTimeout(a.ctx, 30*time.Second)
		defer cancel()
		out, e := inject.Inject(ctx, tool, g.PID)
		a.post(func() {
			p.injecting = false
			if e != nil {
				a.say("注入失败：" + out)
				a.refreshInject()
				return
			}
			a.say("注入成功。保持游戏主菜单状态后即可进入联机；建议以管理员身份重新运行 CivLink。")
			a.refreshInject()
		})
	}()
}

func (a *app) doRemove() {
	p := &a.play
	if p.injecting {
		return
	}
	g, err := inject.FindGame()
	if err != nil {
		a.say(err.Error())
		return
	}
	tool, err := a.injectTool()
	if err == nil {
		err = tool.Check()
	}
	if err != nil {
		a.say(err.Error())
		return
	}
	p.injecting = true
	p.injectBtn.SetEnabled(false)
	p.injectRemove.SetEnabled(false)
	p.injectNote.SetText("正在移除注入…")
	go func() {
		ctx, cancel := context.WithTimeout(a.ctx, 30*time.Second)
		defer cancel()
		out, e := inject.Remove(ctx, tool, g.PID)
		a.post(func() {
			p.injecting = false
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
