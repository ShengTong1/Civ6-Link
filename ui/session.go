package ui

import (
	"civlink/core/inject"
	"civlink/core/ipc"
	"civlink/core/netx"
	"civlink/core/relay"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"golang.org/x/sys/windows"
)

const maxInviteInput = 2048
const waitingForGame = "等待《文明 VI》启动，随后自动加载联机组件"
const waitingForSocket = "组件已激活，等待游戏打开联机端口"

type startRequest struct {
	options            playOptions
	host, cloud        bool
	nic                nicSelection
	relayAddr, profile string
	admin              relay.Credential
	invite             relay.Invite
	direct             inject.Config
}

type playSession struct {
	request      startRequest
	client       *relay.Client
	invite       string
	game         inject.Game
	process      windows.Handle
	transport    *relay.LocalTransport
	cancelBridge context.CancelFunc
	bridgeDone   chan struct{}
	bridgeErr    error
	retry        bool
	// configDigest is the SHA-256 of the raw config bytes this session last
	// wrote to the game config path. A mismatch on reload means the file was
	// changed by another program (including an unmodeled field or a full
	// replacement), so the rewrite must be rejected rather than silently
	// overwritten. Empty means the session has not written the config yet.
	configDigest string
}

type playIssue struct {
	text  string
	cause error
}

func (e *playIssue) Error() string { return e.text }
func (e *playIssue) Unwrap() error { return e.cause }

func issueDetails(err error) string {
	var issue *playIssue
	if errors.As(err, &issue) && issue.cause != nil {
		detail := []rune(issue.cause.Error())
		if len(detail) > 360 {
			detail = append(detail[:360], '…')
		}
		return issue.text + "\n\n" + string(detail)
	}
	return err.Error()
}

func (a *app) readRequest() (startRequest, error) {
	req := startRequest{host: a.host(), cloud: a.usingCloud(), options: a.options}
	sel, err := a.requestNIC(nicConfigPath())
	if err != nil {
		return req, err
	}
	req.nic = sel
	if a.usingIPv6() {
		sel.IPv4 = ""
		req, err = a.readIPv6Request(req, sel)
		req.options.apply(&req.direct)
		if err != nil || !sel.IsAuto() {
			return req, err
		}
		adapters, err := netx.ListSessionAdapters()
		if err != nil {
			return req, err
		}
		_, auto := ipv6AdapterChoices(adapters)
		a.nic6.address = ipv6HostAddress(auto.ip)
		if a.nic6.address == "" {
			return req, errors.New("自动模式未找到可用 IPv6 地址，请检查网络或改用局域网。")
		}
		return req, nil
	}
	if !req.cloud {
		sel.IPv6 = ""
		resolved, err := resolveNICSelection(sel)
		if err != nil {
			return req, &playIssue{"所选网卡不可用，请在局域网页重新选择。", err}
		}
		if resolved != nil && !resolved.HasIPv4() {
			return req, errors.New("所选网卡没有可用于局域网联机的 IPv4 地址，请重选。")
		}
		if resolved != nil {
			sel.IPv4 = resolved.IPv4.String()
		}
		req.direct, err = buildLANConfig(req.host, a.lanSearch.Checked(), a.lan.code.Text(), sel)
		req.options.apply(&req.direct)
		return req, err
	}

	if !req.host {
		req.invite, err = relay.DecodeInvite(strings.TrimSpace(a.controls().code.Text()))
		if err != nil {
			return req, errors.New("邀请无效，请向房主索取完整的新邀请。")
		}
		return req, nil
	}
	req.relayAddr, err = relayEndpoint(a.cloud.relay.Text())
	if err != nil {
		return req, err
	}
	req.profile = a.cloudSettings.Profile
	key, err := parseCredentialHex(strings.TrimSpace(a.cloud.admin.Text()))
	if err != nil {
		return req, errors.New("请填写服务器管理员提供的开房密钥。")
	}
	req.admin = relay.Credential(key)
	return req, nil
}

func buildLANConfig(host, search bool, input string, sel nicSelection) (inject.Config, error) {
	cfg := inject.DefaultConfig()
	switch {
	case host:
		cfg.Role = "host"
	case search:
		cfg.Role, cfg.Mode = "client", "vlan_broadcast"
		cfg.HostAddress, cfg.VlanBroadcastFanout = "", true
	default:
		target, err := netx.ParseHostInput(input)
		if err != nil {
			return cfg, errors.New("请粘贴房主发来的地址或地址邀请码。")
		}
		cfg.Role, cfg.HostAddress, cfg.HostPort = "client", target.Host, uint16(target.Port)
		// Manual target: do not fan out to the whole subnet/limited broadcast.
		// Discovery must go only to the configured host; if it cannot resolve
		// the DLL reports the failure instead of broadcasting.
		cfg.VlanBroadcastFanout = false
	}
	applyNICToInjectConfig(&cfg, sel)
	return cfg, cfg.Validate()
}

// readIPv6Request builds a direct IPv6 session request. The host shares its
// adapter's IPv6 address; the guest pastes an IPv6 address or an ICV6 share code.
// Every failure returns a clear message so the UI never fails silently.
func (a *app) readIPv6Request(req startRequest, sel nicSelection) (startRequest, error) {
	if req.host {
		resolved, err := validateIPv6Host(sel)
		if err != nil {
			return req, err
		}
		cfg, err := buildIPv6DirectConfig(true, "", 0, resolved)
		if err != nil {
			return req, &playIssue{"无法准备 IPv6 直连房主配置。", err}
		}
		req.direct = cfg
		return req, nil
	}
	input, resolved, err := validateIPv6Guest(sel, a.controls().code.Text())
	if err != nil {
		return req, err
	}
	cfg, err := buildIPv6DirectConfig(false, input.Host, input.Port, resolved)
	if err != nil {
		return req, &playIssue{"无法准备 IPv6 直连客机配置。", err}
	}
	req.direct = cfg
	return req, nil
}

func (a *app) startPlay() {
	if a.busy || a.armed {
		return
	}
	a.issue = nil
	a.feedback.SetText("")
	if a.session != nil {
		if a.session.retry {
			a.session.retry = false
			a.armed = true
			a.message = waitingForGame
			a.render()
			a.tick()
		}
		return
	}
	req, err := a.readRequest()
	if err != nil {
		a.message, a.issue = "未开始", err
		a.render()
		return
	}
	if !req.cloud {
		a.pending = req
		a.armed = true
		a.message = waitingForGame
		a.render()
		a.tick()
		return
	}

	if req.host {
		if err := a.persistRelay(req.relayAddr); err != nil {
			a.message, a.issue = "未开始", err
			a.render()
			return
		}
	}
	a.busy = true
	a.message = "正在连接云中继…"
	a.render()
	go func() {
		session, err := connectCloud(a.ctx, req)
		a.post(func() {
			a.busy = false
			if err != nil {
				msg := cloudErrorText(err)
				a.message, a.issue = "未开始", &playIssue{msg, err}
				a.render()
				return
			}
			a.session = session
			if req.host {
				a.cloud.code.SetText(session.invite)
			}
			a.armed = true
			a.message = waitingForGame
			a.render()
			a.tick()
		})
	}()
}

func (a *app) tick() {
	a.refreshIdleNIC()
	if a.busy {
		return
	}
	s := a.session
	if s != nil && s.process != 0 && !gameRunning(s.process) {
		s.releaseGame()
		s.retry = !s.request.options.Auto
		a.armed = !s.retry
		a.issue = nil
		if s.retry {
			a.message = manualStart
			a.render()
		}
	}
	if s != nil && s.client != nil && a.issue == nil {
		select {
		case <-s.client.Done():
			a.armed = false
			a.message = "云房间已终止"
			a.issue = errors.New("云房间已终止，请停止联机后重新建房或加入。")
			a.render()
			return
		default:
		}
	}
	if a.armed {
		g, err := inject.FindGame()
		if err != nil {
			if !strings.HasPrefix(err.Error(), "未检测到") {
				a.armed = false
				if s != nil {
					s.retry = true
				}
				a.message, a.issue = "无法准备游戏", &playIssue{"请确认只打开了一个游戏窗口。", err}
				a.render()
				return
			}
			if (s == nil && !a.pending.options.Auto) || (s != nil && !s.request.options.Auto) {
				a.armed = false
				if s != nil {
					s.retry = true
				}
				a.message = manualStart
				a.render()
				return
			}
			message := waitingForGame
			if s != nil && s.client != nil {
				message = waitingForGame
				if !s.client.Snapshot().Connected {
					message = "正在重新连接云中继…"
				}
			}
			if message != a.message {
				a.message = message
				a.render()
			}
			return
		}
		if s == nil {
			s = &playSession{request: a.pending}
		}
		a.attach(s, g)
		return
	}
	if s != nil && s.process != 0 && a.issue == nil {
		message := "正在连接云中继…"
		ready, warningText, err := s.gameStatus()
		if err != nil {
			a.message, a.issue = "联机通道异常", err
			a.render()
			return
		}
		if warningText != "" {
			message = "联机提醒 · " + warningText
		} else if s.client != nil && s.transport != nil && !s.transport.Stats().Connected {
			message = "正在连接云中继…"
		} else if ready {
			message = "已就绪，可以进入游戏"
		} else {
			// The DLL is still waiting (relay Ready or the game opening its
			// sockets): show a waiting message instead of an error.
			message = waitingForSocket
		}
		if s.client != nil && !s.client.Snapshot().Connected {
			message = "正在重新连接云中继…"
		}
		if message != a.message {
			a.message = message
			a.render()
		}
	}
}

func (s *playSession) bridgeStatus() error {
	if s.client == nil {
		return nil
	}
	select {
	case <-s.client.Done():
		return errors.New("云房间已终止")
	default:
	}
	select {
	case <-s.bridgeDone:
		return &playIssue{"本地管道已断开，请重启游戏。", s.bridgeErr}
	default:
	}
	stats := s.transport.Stats()
	wan := s.client.Snapshot()
	if !stats.Connected || stats.LocalPeer == 0 || stats.LocalPeer != wan.PeerID || stats.HostPeer != wan.HostPeerID {
		return errors.New("本地管道未确认就绪，请重启游戏。")
	}
	return nil
}

func (s *playSession) gameStatus() (bool, string, error) {
	if err := s.bridgeStatus(); err != nil {
		return false, "", err
	}
	var reader ipc.StateReader
	defer reader.Close()
	snap, err := reader.Read(s.game.PID)
	if err != nil {
		return false, "", err
	}
	ready, hint, err := sessionStatus(snap, s.game.PID, s.request.cloud)
	if err == nil && s.request.cloud {
		hint = cloudHint(snap, s.request.host)
	} else if err == nil && hint == "" && s.request.direct.ConfigSeq != 0 && snap.ConfigSeq != s.request.direct.ConfigSeq {
		hint = "等待游戏确认配置重载，若持续无响应请停止后重试"
	}
	return ready, hint, err
}

func sessionStatus(snap *ipc.Snapshot, pid uint32, cloud bool) (bool, string, error) {
	ready, err := inject.HookStatus(snap, pid)
	if err != nil || cloud {
		return ready, "", err
	}
	// Keep polling recoverable warnings so a later successful send clears them.
	return ready, snap.LastError, nil
}

func (a *app) attach(s *playSession, game inject.Game) {
	a.armed = false
	a.busy = true
	a.message = "正在加载联机组件…"
	a.render()
	go func() {
		err := s.attachGame(a.ctx, game)
		if err != nil && s.process == 0 && s.client != nil {
			_ = s.stop(a.ctx)
			s.client = nil
		}
		a.post(func() {
			a.busy = false
			if err != nil {
				a.message, a.issue = "游戏准备失败", err
				if s.process != 0 {
					a.session = s
				} else {
					a.session = nil
					if s.request.cloud && s.request.host {
						a.cloud.code.SetText("")
					}
				}
			} else {
				a.session = s
				a.message = waitingForSocket
				hint := "在游戏中打开「多人模式 → 局域网」。"
				if s.request.cloud && !s.request.host {
					hint = "房主建好局域网房间后，刷新游戏列表即可自动搜索同一云房间。"
				}
				a.feedback.SetText(hint)
			}
			a.render()
		})
	}()
}

func (s *playSession) attachGame(parent context.Context, game inject.Game) error {
	if !ipc.IsAdmin() {
		return errors.New("请关闭 CivLink，再以管理员身份打开以连接游戏。")
	}
	exe, err := os.Executable()
	if err != nil {
		return &playIssue{"无法找到 CivLink 程序。", err}
	}
	tool := inject.Tools(exe)
	if err = tool.VerifyChecksums(); err != nil {
		return &playIssue{"游戏连接组件缺失或损坏，请重新解压发行包。", err}
	}
	process, err := windows.OpenProcess(windows.SYNCHRONIZE, false, game.PID)
	if err != nil {
		return &playIssue{"无法访问游戏，请重启游戏后重试。", err}
	}
	defer func() {
		if s.process == 0 {
			windows.CloseHandle(process)
		}
	}()
	ctx, cancel := context.WithTimeout(parent, 40*time.Second)
	defer cancel()
	loaded, err := inject.Status(ctx, tool, game.PID)
	if err != nil || loaded {
		if loaded {
			return errors.New("游戏已接入其他联机会话，请重启游戏。")
		}
		return &playIssue{"无法确认游戏状态，请重启游戏。", err}
	}
	cfg := s.request.direct
	if s.client != nil {
		cfg, err = s.prepareBridge(parent, game)
	}
	if err == nil {
		err = s.writeConfig(game.Exe, cfg)
	}
	if err != nil {
		s.closeBridge()
		return &playIssue{"无法准备游戏连接，请重启游戏后重试。", err}
	}
	if !gameRunning(process) {
		s.closeBridge()
		return errors.New("游戏已关闭，请重新启动后重试。")
	}
	out, err := inject.Inject(ctx, tool, game.PID)
	if err == nil {
		err = s.bridgeStatus()
	} else if s.client != nil {
		select {
		case <-s.bridgeDone:
			err = s.bridgeStatus()
		default:
		}
	}
	if err != nil {
		// An interrupted helper can leave the module loaded. Keep ownership
		// until it is confirmed unloaded, so Stop can finish the cleanup.
		statusCtx, stop := context.WithTimeout(parent, 5*time.Second)
		defer stop()
		loaded, statusErr := inject.Status(statusCtx, tool, game.PID)
		if !gameRunning(process) || (!loaded && statusErr == nil) {
			s.closeBridge()
		} else {
			s.game, s.process = game, process
		}
		return &playIssue{err.Error(), fmt.Errorf("%w (%s)", err, out)}
	}
	s.game, s.process = game, process
	return nil
}

func gameRunning(handle windows.Handle) bool {
	wait, err := windows.WaitForSingleObject(handle, 0)
	return err != nil || wait != windows.WAIT_OBJECT_0
}

func (s *playSession) releaseGame() {
	s.closeBridge()
	windows.CloseHandle(s.process)
	s.game, s.process = inject.Game{}, 0
}

func (s *playSession) stop(parent context.Context) error {
	if s.process != 0 {
		if gameRunning(s.process) {
			exe, err := os.Executable()
			if err != nil {
				return err
			}
			tool := inject.Tools(exe)
			ctx, cancel := context.WithTimeout(parent, 52*time.Second)
			defer cancel()
			if _, err := inject.Remove(ctx, tool, s.game.PID); err != nil && gameRunning(s.process) {
				loaded, statusErr := inject.Status(ctx, tool, s.game.PID)
				if loaded || statusErr != nil {
					return err
				}
			}
		}
		s.releaseGame()
	}
	if s.client != nil {
		if s.request.host {
			_ = s.client.EndRoom()
		} else {
			_ = s.client.Leave()
		}
		s.client.Close()
	}
	return nil
}

func (a *app) stopPlay() {
	if a.busy {
		return
	}
	a.armed = false
	a.pending = startRequest{}
	if a.session == nil {
		a.resetChoice()
		return
	}
	s := a.session
	a.busy = true
	a.message, a.issue = "正在停止联机…", nil
	a.render()
	go func() {
		err := s.stop(a.ctx)
		a.post(func() {
			a.busy = false
			if err != nil {
				a.closing = false
				a.message, a.issue = "联机尚未停止", &playIssue{"请先退出文明 VI，再点停止联机。", err}
				a.render()
				return
			}
			a.session = nil
			if a.closing {
				a.mw.Close()
				return
			}
			a.resetChoice()
		})
	}()
}
