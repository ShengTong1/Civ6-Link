package ui

import (
	"civlink/core/bridge"
	"civlink/core/inject"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/lxn/walk"
	"golang.org/x/sys/windows"
)

const bridgeInvitePrefix = "CLB1-"

type bridgeInvite struct {
	room  uint32
	token uint64
}

func newBridgeInvite() (bridgeInvite, error) {
	for {
		var b [12]byte
		if _, err := rand.Read(b[:]); err != nil {
			return bridgeInvite{}, err
		}
		i := bridgeInvite{binary.BigEndian.Uint32(b[:4]), binary.BigEndian.Uint64(b[4:])}
		if i.room != 0 && i.token != 0 {
			return i, nil
		}
	}
}

func (i bridgeInvite) code() string {
	var b [12]byte
	binary.BigEndian.PutUint32(b[:4], i.room)
	binary.BigEndian.PutUint64(b[4:], i.token)
	return bridgeInvitePrefix + base64.RawURLEncoding.EncodeToString(b[:])
}

func parseBridgeInvite(code string) (bridgeInvite, error) {
	code = strings.TrimSpace(code)
	encoded, ok := strings.CutPrefix(code, bridgeInvitePrefix)
	if ok && len(encoded) == base64.RawURLEncoding.EncodedLen(12) {
		if b, err := base64.RawURLEncoding.Strict().DecodeString(encoded); err == nil && len(b) == 12 {
			i := bridgeInvite{binary.BigEndian.Uint32(b[:4]), binary.BigEndian.Uint64(b[4:])}
			if i.room != 0 && i.token != 0 {
				return i, nil
			}
		}
	}
	return bridgeInvite{}, errors.New("Bridge 邀请无效，请粘贴房主生成的完整 CLB1 邀请")
}

func bridgeConfigs(role string, invite bridgeInvite, patch bool) (bridge.BridgeConfig, inject.Config) {
	cfg := bridge.DefaultBridgeConfig(role)
	cfg.Room, cfg.RelayToken = invite.room, invite.token
	cfg.RelayAddr = bridge.CloudRelayPresetAddr
	cfg.RequireRelay = true
	cfg.STUNServers = []string{"stun.l.google.com:19302"}

	dll := bridge.HostBridgeDLLConfig()
	if role == bridge.RoleClient {
		dll = bridge.GuestBridgeDLLConfigForPorts(cfg.DataPort, cfg.DiscPortBase)
	}
	return cfg, inject.Config{
		Version: dll.Version, Role: dll.Role, Mode: dll.Mode, HostAddress: dll.HostAddress,
		HostPort: dll.HostPort, GamePort: dll.GamePort, DiscoveryPortBase: dll.DiscoveryPortBase,
		BridgeDiscoveryBase: dll.BridgeDiscoveryBase, EnableP2P: dll.EnableP2P,
		EnableEnginePatch: patch, VlanBroadcastFanout: dll.VlanBroadcastFanout,
		MtuClamp1200: dll.MtuClamp1200, LogLevel: dll.LogLevel, ConfigSeq: dll.ConfigSeq,
	}
}

func readBridgePref(path string) bool {
	b, err := os.ReadFile(path)
	return err == nil && strings.TrimSpace(string(b)) == "on"
}

func writeBridgePref(path string, enabled bool) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	value := "off\n"
	if enabled {
		value = "on\n"
	}
	return inject.WriteConfigBytes(path, []byte(value))
}

func bridgePrefPath() string {
	return filepath.Join(filepath.Dir(routePrefPath()), "bridge.txt")
}

// bridgeInjection owns the active session or the remaining cleanup steps after
// a failure. Cleared steps are never repeated if the player retries cleanup.
type bridgeInjection struct {
	closeBridge func() error
	unload      func(context.Context) error
	restore     func() error
}

func (s *bridgeInjection) stop(ctx context.Context) error {
	if s.closeBridge != nil {
		if err := s.closeBridge(); err != nil {
			return fmt.Errorf("关闭 Bridge：%w", err)
		}
		s.closeBridge = nil
	}
	if s.unload != nil {
		if err := s.unload(ctx); err != nil {
			return fmt.Errorf("移除 Bridge 注入：%w", err)
		}
		s.unload = nil
	}
	if s.restore != nil {
		if err := s.restore(); err != nil {
			return fmt.Errorf("恢复注入配置：%w", err)
		}
		s.restore = nil
	}
	return nil
}

// captureInjectConfig keeps the original bytes in memory. If there was no
// original config, cleanup deletes only the config created by this session.
func captureInjectConfig(path string) (func() error, error) {
	original, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return func() error {
			err := os.Remove(path)
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}, nil
	}
	if err != nil {
		return nil, err
	}
	return func() error { return inject.WriteConfigBytes(path, original) }, nil
}

func startBridgeInjection(ctx context.Context, g inject.Game, tool inject.Tool, cfg bridge.BridgeConfig, dll inject.Config) (*bridgeInjection, error) {
	// Hold a handle until cleanup so a recycled PID cannot be mistaken for the
	// original game. A signaled handle also permits rollback after game exit.
	handle, err := windows.OpenProcess(windows.SYNCHRONIZE, false, g.PID)
	if err != nil {
		return nil, fmt.Errorf("无法跟踪游戏进程：%w", err)
	}
	closeHandle := true
	defer func() {
		if closeHandle {
			windows.CloseHandle(handle)
		}
	}()
	probe, cancel := context.WithTimeout(ctx, 5*time.Second)
	loaded, err := inject.Status(probe, tool, g.PID)
	cancel()
	if err != nil {
		return nil, fmt.Errorf("无法确认当前注入状态：%w", err)
	}
	if loaded {
		return nil, errors.New("游戏已有注入，请先移除注入再启动 Bridge")
	}
	path := inject.ConfigPath(g.Exe)
	restore, err := captureInjectConfig(path)
	if err != nil {
		return nil, fmt.Errorf("无法读取原注入配置：%w", err)
	}
	b, err := bridge.NewBridge(cfg)
	if err != nil {
		return nil, err
	}
	if err := b.Start(); err != nil {
		b.Close()
		return nil, err
	}
	if err := inject.WriteConfig(path, dll); err != nil {
		b.Close()
		return nil, fmt.Errorf("写入 Bridge 注入配置失败：%w", err)
	}
	closeHandle = false
	s := &bridgeInjection{closeBridge: b.Close, restore: restore}
	s.unload = func(ctx context.Context) error {
		state, err := windows.WaitForSingleObject(handle, 0)
		if err != nil {
			return err
		}
		if state != windows.WAIT_OBJECT_0 {
			if _, err := inject.Remove(ctx, tool, g.PID); err != nil {
				return err
			}
		}
		windows.CloseHandle(handle)
		return nil
	}
	run, cancel := context.WithTimeout(ctx, 30*time.Second)
	_, err = inject.Inject(run, tool, g.PID)
	cancel()
	if err != nil {
		cleanup, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		if stopErr := s.stop(cleanup); stopErr != nil {
			return s, fmt.Errorf("注入失败：%w（清理失败：%s）", err, stopErr)
		}
		return nil, fmt.Errorf("注入失败：%w", err)
	}
	return s, nil
}

func (a *app) bridgeEnabled() bool {
	return a.play.bridgeToggle != nil && a.play.bridgeToggle.Checked()
}

func (a *app) updateBridgeControls() {
	p := &a.play
	if !a.ready || p.bridgeToggle == nil {
		return
	}
	on := a.bridgeEnabled()
	idle := !p.injecting && p.bridgeSession == nil
	host := p.injectRole.CurrentIndex() == 1
	p.bridgeToggle.SetEnabled(!p.injecting)
	p.injectRole.SetEnabled(idle)
	p.injectPatch.SetEnabled(idle)
	p.injectHost.SetEnabled(!on)
	p.bridgeInvite.SetEnabled(on)
	p.bridgeInvite.SetReadOnly(host || !idle)
	p.bridgeGenerate.SetEnabled(on && host && idle)
	p.bridgeCopy.SetEnabled(on && host && p.bridgeInvite.Text() != "")
}

func (a *app) changeBridgeRole() {
	if !a.ready {
		return
	}
	a.play.bridgeInvite.SetText("")
	a.updateBridgeControls()
}

func (a *app) toggleBridge() {
	on := a.bridgeEnabled()
	if !on && !a.stopBridgeInjection() {
		a.play.bridgeToggle.SetChecked(true)
		return
	}
	if err := writeBridgePref(bridgePrefPath(), on); err != nil {
		a.play.bridgeToggle.SetChecked(!on)
		a.updateBridgeControls()
		a.say("无法保存 Bridge 开关：" + err.Error())
		return
	}
	a.updateBridgeControls()
	if on {
		a.say("已启用 Bridge 实验选项。房主生成邀请，客机粘贴同一邀请，然后各自注入。")
	} else {
		a.play.bridgeInvite.SetText("")
		a.say("Bridge 已关闭。下一次注入将使用原直连设置。")
	}
}

func (a *app) generateBridgeInvite() {
	invite, err := newBridgeInvite()
	if err != nil {
		a.say("无法生成 Bridge 邀请：" + err.Error())
		return
	}
	a.play.bridgeInvite.SetText(invite.code())
	a.updateBridgeControls()
	a.say(fmt.Sprintf("Bridge 房间 %08X 已生成，请将邀请私发给好友。", invite.room))
}

func (a *app) copyBridgeInvite() {
	if err := walk.Clipboard().SetText(a.play.bridgeInvite.Text()); err != nil {
		a.say("剪贴板不可用，请稍后再试。")
		return
	}
	a.say("Bridge 邀请已复制，请私发给可信好友。")
}

func (a *app) doBridgeInject(g inject.Game, tool inject.Tool) {
	p := &a.play
	invite, err := parseBridgeInvite(p.bridgeInvite.Text())
	if err != nil {
		if p.injectRole.CurrentIndex() == 1 {
			a.say("请先生成 Bridge 邀请")
		} else {
			a.say(err.Error())
		}
		return
	}
	role := bridge.RoleClient
	if p.injectRole.CurrentIndex() == 1 {
		role = bridge.RoleHost
	}
	cfg, dll := bridgeConfigs(role, invite, p.injectPatch.Checked())
	p.injecting = true
	p.injectBtn.SetEnabled(false)
	p.injectRemove.SetEnabled(false)
	a.updateBridgeControls()
	p.bridgeNote.SetText("Bridge：正在注册中继并注入…")
	go func() {
		s, err := startBridgeInjection(a.ctx, g, tool, cfg, dll)
		a.post(func() {
			p.injecting = false
			p.bridgeSession = s
			if err != nil {
				message := "Bridge 启动失败"
				if s != nil {
					message += "，请点击「移除注入」重试清理"
				}
				p.bridgeNote.SetText("Bridge：" + message)
				a.say(message + "：" + err.Error())
			} else {
				p.bridgeNote.SetText(fmt.Sprintf("Bridge：已启动，房间 %08X 已注册", invite.room))
				a.say("Bridge 已启动并完成注入。请从游戏的局域网界面联机。")
			}
			a.updateBridgeControls()
			a.refreshInject()
		})
	}()
}

func (a *app) stopBridgeInjection() bool {
	p := &a.play
	if p.injecting {
		a.say("请等待当前注入操作完成")
		return false
	}
	if p.bridgeSession == nil {
		return true
	}
	ctx, cancel := context.WithTimeout(a.ctx, 30*time.Second)
	defer cancel()
	if err := p.bridgeSession.stop(ctx); err != nil {
		if p.bridgeNote != nil {
			p.bridgeNote.SetText("Bridge：清理未完成，请点击「移除注入」重试")
		}
		a.say(err.Error())
		return false
	}
	p.bridgeSession = nil
	if p.bridgeNote != nil {
		p.bridgeNote.SetText("Bridge：已停止，原注入配置已恢复")
	}
	a.updateBridgeControls()
	a.refreshInject()
	a.say("Bridge 已停止，注入已移除，原配置已恢复。")
	return true
}
