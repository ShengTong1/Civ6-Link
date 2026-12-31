package ui

import (
	"civlink/core/inject"
	"civlink/core/ipc"
	"civlink/core/netx"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/lxn/walk"
	. "github.com/lxn/walk/declarative"
)

const manualStart = "自动注入已关闭，请进入游戏主菜单后再点开始联机"

// Only preferences belong here. Never serialize a startRequest or an invitation.
type playOptions struct {
	Auto, Patch, P2P, MTU bool
	Log                   int
}

type savedDirect struct {
	Tab          int
	Host, Search bool
	Address      string
}

func directChoice(tab int, host, search bool, input string) (savedDirect, error) {
	if tab != lanTab && tab != ipv6Tab {
		return savedDirect{}, errors.New("仅支持记住直连设置")
	}
	p := savedDirect{Tab: tab, Host: host, Search: tab == lanTab && !host && search}
	if host || p.Search {
		return p, nil
	}
	parse := netx.ParseHostInput
	if tab == ipv6Tab {
		parse = parseIPv6HostInput
	}
	target, err := parse(input)
	if err != nil {
		return savedDirect{}, err
	}
	p.Address = target.Host
	return p, nil
}

func (a *app) restoreDirect() {
	var saved savedDirect
	path := playOptionsPath()
	if path == "" {
		return
	}
	b, err := os.ReadFile(filepath.Join(filepath.Dir(path), "direct.json"))
	if err != nil || json.Unmarshal(b, &saved) != nil {
		return
	}
	p, err := directChoice(saved.Tab, saved.Host, saved.Search, saved.Address)
	if err != nil {
		return
	}
	a.tabs.SetCurrentIndex(p.Tab)
	if !p.Host {
		a.controls().role.SetCurrentIndex(1)
	}
	a.lanSearch.SetChecked(p.Search)
	a.controls().code.SetText(p.Address)
	a.render()
}

func (a *app) rememberDirect(remember bool) error {
	path := playOptionsPath()
	if path == "" {
		return errors.New("未找到用户配置目录")
	}
	path = filepath.Join(filepath.Dir(path), "direct.json")
	if !remember {
		err := os.Remove(path)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	p, err := directChoice(a.tabIndex, a.host(), a.lanSearch.Checked(), a.controls().code.Text())
	if err != nil {
		return err
	}
	b, err := json.Marshal(p)
	if err != nil {
		return err
	}
	if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	return inject.WriteConfigBytes(path, b)
}

func playOptionsPath() string {
	base, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(base, "CivLink", "play.json")
}
func loadPlayOptions(path string) playOptions {
	defaults := playOptions{Auto: true, Patch: true, P2P: true, Log: 2}
	o := defaults
	b, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(b, &o) != nil || o.Log < 0 || o.Log > 3 {
		return defaults
	}
	return o
}
func (o playOptions) save(path string) error {
	if path == "" || o.Log < 0 || o.Log > 3 {
		return errors.New("请检查用户目录及日志级别")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(o, "", "  ")
	if err != nil {
		return err
	}
	return inject.WriteConfigBytes(path, b)
}
func (o playOptions) apply(c *inject.Config) {
	c.EnableEnginePatch = o.Patch
	c.EnableP2P = o.P2P && !c.IsCloud()
	c.LogLevel = o.Log
	c.MtuClamp1200 = o.MTU
}
func (o playOptions) reload(c inject.Config, input string, search bool) (inject.Config, error) {
	if c.IsCloud() {
		return c, errors.New("请停止云中继后重新联机")
	}
	if c.Role == "client" {
		switch {
		case c.Mode == "ipv6":
			target, err := parseIPv6HostInput(input)
			if err != nil {
				return c, err
			}
			c.HostAddress, c.HostPort = target.Host, uint16(target.Port)
		case search:
			c.Mode, c.HostAddress, c.VlanBroadcastFanout = "vlan_broadcast", "", true
		default:
			target, err := netx.ParseHostInput(input)
			if err != nil {
				return c, err
			}
			c.Mode, c.HostAddress, c.HostPort = "auto", target.Host, uint16(target.Port)
			// Switching back from search to a manual target turns fanout off so
			// an unresolved host is reported instead of broadcast.
			c.VlanBroadcastFanout = false
		}
	}
	c.ConfigSeq++
	o.apply(&c)
	return c, c.Validate()
}

func cloudHint(s *ipc.Snapshot, host bool) string {
	switch {
	case s.LastError != "":
		return s.LastError
	case host && s.Has(ipc.FlagLobbyActive):
		return "云房间发现通道已打开，请好友刷新局域网列表"
	case !host && s.Has(ipc.FlagHostConnected):
		return "已连接云房主"
	case !host && s.Has(ipc.FlagSearching):
		return "正在云房间内搜索，请确认房主已在游戏内建房"
	}
	return ""
}

func (a *app) advanced() {
	if a.busy || a.armed {
		a.feedback.SetText("请先完成操作或取消等待。")
		return
	}
	if err := a.optionsDialog(true); err != nil {
		a.feedback.SetText(err.Error())
	}
}

func (a *app) optionsDialog(run bool) error {
	var dlg *walk.Dialog
	var auto, patch, p2p, mtu, search *walk.CheckBox
	var log *walk.ComboBox
	var target *walk.LineEdit
	s := a.session
	live := s != nil && !s.request.cloud && s.process != 0
	guest := live && !s.request.host
	lan := guest && !a.usingIPv6()
	address := ""
	if guest {
		address = s.request.direct.HostAddress
	}
	values := func() playOptions {
		return playOptions{Auto: auto.Checked(), Patch: patch.Checked(), P2P: p2p.Checked(), MTU: mtu.Checked(), Log: log.CurrentIndex()}
	}
	fail := func(err error) { walk.MsgBox(dlg, "联机选项", err.Error(), walk.MsgBoxIconWarning) }
	remember := func(keep bool) func() {
		return func() {
			if err := a.rememberDirect(keep); err != nil {
				fail(err)
				return
			}
			if keep {
				a.feedback.SetText("下次打开时恢复当前直连页、身份和地址或搜索方式。")
			} else {
				a.feedback.SetText("已清除记住的直连设置。")
			}
			dlg.Accept()
		}
	}
	save := func() {
		o := values()
		if err := o.save(playOptionsPath()); err != nil {
			fail(err)
			return
		}
		a.options = o
		a.feedback.SetText("已保存，下一次开始新会话时生效。")
		dlg.Accept()
	}
	update := func() {
		if !live || a.session != s || a.busy || a.armed || s.process == 0 || !gameRunning(s.process) {
			fail(errors.New("当前会话已变化，请重新打开设置"))
			return
		}
		o := values()
		cfg, err := o.reload(s.request.direct, target.Text(), lan && search.Checked())
		if err != nil {
			fail(err)
			return
		}
		if walk.MsgBox(dlg, "应用到本局", "重载可能中断连接。已退回游戏主菜单？", walk.MsgBoxYesNo|walk.MsgBoxDefButton2) != walk.DlgCmdYes {
			return
		}
		if a.busy || a.armed || a.session != s {
			fail(errors.New("当前会话已变化，请重新打开设置"))
			return
		}
		if err = s.writeDirect(cfg); err != nil {
			fail(err)
			return
		}
		s.request.direct, s.request.options = cfg, o
		a.issue = nil
		if guest {
			a.controls().code.SetText(target.Text())
			if lan {
				a.lanSearch.SetChecked(search.Checked())
			}
		}
		a.feedback.SetText(fmt.Sprintf("已写入配置 #%d，可在状态与工具核对重载序号。", cfg.ConfigSeq))
		dlg.Accept()
	}
	o := a.options
	if live {
		o = s.request.options
	}
	d := Dialog{AssignTo: &dlg, Title: "联机选项", Layout: VBox{}, MinSize: Size{Width: 420}, Children: []Widget{
		CheckBox{AssignTo: &auto, Text: "点开始后等待游戏启动并自动注入（含重启）", Checked: o.Auto},
		bar(CheckBox{AssignTo: &patch, Text: "引擎补丁", Checked: o.Patch}, CheckBox{AssignTo: &p2p, Text: "直连模式启用 P2P", Checked: o.P2P}, HSpacer{}),
		CheckBox{AssignTo: &mtu, Text: "写入 MTU 1200 兼容选项（当前引擎未限包）", Checked: o.MTU},
		bar(fieldLabel("日志级别"), ComboBox{AssignTo: &log, Model: []string{"关闭", "错误", "信息", "调试"}, CurrentIndex: o.Log}, HSpacer{}),
		note("云中继始终关闭 P2P，凭邀请自动发现同房游戏。"),
		bar(PushButton{Visible: !a.usingCloud() && a.idle(), Text: "记住当前直连身份和地址", OnClicked: remember(true)}, PushButton{Text: "清除直连记录", OnClicked: remember(false)}, HSpacer{}),
		LineEdit{AssignTo: &target, Visible: guest, Text: address, MaxLength: maxInviteInput, CueBanner: "本局房主地址或地址码"},
		CheckBox{AssignTo: &search, Visible: lan, Text: "本局自动搜索（忽略地址）", Checked: lan && s.request.direct.Mode == "vlan_broadcast"},
		bar(HSpacer{}, PushButton{Visible: live, Text: "仅重载本局", OnClicked: update}, PushButton{Text: "保存供下次使用", OnClicked: save}),
	}}
	if err := d.Create(a.mw); err != nil {
		return err
	}
	defer dlg.Dispose()
	if values() != o {
		return errors.New("联机选项初始化失败")
	}
	if run {
		dlg.Run()
	}
	return nil
}

// writeConfig writes cfg to the game config path, merging any unmodeled
// foreign fields from the current file (so DLL-supported options such as
// debug_block_p2p survive a rewrite), and records the digest of what was
// actually written. This is used both for the initial attach (new session
// takeover) and for hot reloads.
func (s *playSession) writeConfig(exe string, cfg inject.Config) error {
	if !filepath.IsAbs(exe) {
		return errors.New("游戏程序路径无效")
	}
	path := inject.ConfigPath(exe)
	oldRaw, err := inject.ReadConfigRaw(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return s.replaceConfig(path, cfg, oldRaw)
}

func (s *playSession) replaceConfig(path string, cfg inject.Config, oldRaw []byte) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	b, err := inject.ConfigRawFrom(cfg, oldRaw)
	if err != nil {
		return err
	}
	if err := inject.ReplaceConfigBytes(path, b, oldRaw); err != nil {
		return err
	}
	s.configDigest = inject.RawDigest(b)
	return nil
}

func (s *playSession) writeDirect(cfg inject.Config) error {
	if s.request.cloud || cfg.IsCloud() || s.process == 0 || !gameRunning(s.process) {
		return errors.New("没有可重载的直连会话")
	}
	path := inject.ConfigPath(s.game.Exe)
	oldRaw, err := inject.ReadConfigRaw(path)
	if err != nil {
		return err
	}
	// Ownership of the on-disk config: the modeled fields must still match the
	// in-memory request snapshot this session started from. Otherwise the
	// config was changed by another program (or this is a stale snapshot from
	// before the caller refreshed s.request.direct) and must not be rewritten.
	prev := inject.DefaultConfig()
	if err := json.Unmarshal(oldRaw, &prev); err != nil {
		return err
	}
	if prev != s.request.direct {
		return errors.New("游戏配置已被其他程序修改，请停止联机后重试")
	}
	// Even when the modeled fields match, an unmodeled field (such as
	// debug_block_p2p) or a full replacement changes the raw bytes this session
	// wrote, so compare digests to catch those external changes too.
	if s.configDigest != "" && inject.RawDigest(oldRaw) != s.configDigest {
		return errors.New("游戏配置已被其他程序修改，请停止联机后重试")
	}
	return s.replaceConfig(path, cfg, oldRaw)
}
