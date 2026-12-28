package ui

import (
	"civlink/core/inject"
	"civlink/core/ipc"
	"civlink/core/relay"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/lxn/walk"
	. "github.com/lxn/walk/declarative"
)

// cloudRole identifies the local player in a cloud room.
type cloudRole int

const (
	cloudRoleHost cloudRole = iota
	cloudRoleGuest
)

// cloudState is the observable state of the cloud session for the UI.
type cloudState int

const (
	cloudIdle cloudState = iota
	cloudCreating
	cloudJoining
	cloudConnected
	cloudInjecting
	cloudError
)

// cloudErrorKind classifies a cloud failure for user-facing messages.
type cloudErrorKind int

const (
	cloudErrNone cloudErrorKind = iota
	cloudErrUnreachable
	cloudErrRoomMissing
	cloudErrExpired
	cloudErrFull
	cloudErrUnauthorized
	cloudErrVersion
	cloudErrRateLimited
	cloudErrInvite
	cloudErrNetwork
	cloudErrOther
)

// mapCloudError maps a relay error to a user-facing kind and message. It
// distinguishes server-unreachable, room missing/expired/full, bad credential,
// version mismatch, rate limiting and local network errors.
func mapCloudError(err error) (cloudErrorKind, string) {
	if err == nil {
		return cloudErrNone, ""
	}
	var code relay.ErrorCode
	if errors.As(err, &code) {
		switch code {
		case relay.CodeUnauthorized:
			return cloudErrUnauthorized, "开房凭据或加入凭据无效（未授权）"
		case relay.CodeRoomMissing:
			return cloudErrRoomMissing, "房间不存在或已结束，请让房主重新创建"
		case relay.CodeExpired:
			return cloudErrExpired, "房间或邀请已过期"
		case relay.CodeRoomFull:
			return cloudErrFull, "房间已满，无法加入"
		case relay.CodeVersion:
			return cloudErrVersion, "协议版本不支持，请更新 CivLink"
		case relay.CodeRateLimited:
			return cloudErrRateLimited, "请求过于频繁，已被限流，请稍后重试"
		case relay.CodeInvalid:
			return cloudErrOther, "操作无效"
		case relay.CodeOffline:
			return cloudErrNetwork, "与中继的连接已断开"
		}
	}
	if errors.Is(err, relay.ErrInvite) {
		return cloudErrInvite, "邀请无效或已过期，请粘贴房主生成的完整 CLB3 邀请"
	}
	if errors.Is(err, relay.ErrVersion) {
		return cloudErrVersion, "协议版本不支持，请更新 CivLink"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return cloudErrUnreachable, "连接中继超时，请检查服务器地址与网络"
	}
	msg := err.Error()
	lower := strings.ToLower(msg)
	if strings.Contains(lower, "no usable udp") || strings.Contains(lower, "network is unreachable") ||
		strings.Contains(lower, "no route") {
		return cloudErrNetwork, "本机网卡无可用路由，请检查网卡选择与网络连接"
	}
	if strings.Contains(lower, "dial") || strings.Contains(lower, "lookup") || strings.Contains(lower, "connection refused") {
		return cloudErrUnreachable, "无法连接中继服务器，请检查地址与网络"
	}
	return cloudErrOther, "云中继错误：" + msg
}

// cloudPanel holds the cloud session state and the walk widgets. Pure logic
// (config building, error mapping, invite display) is kept separate so it can be
// unit tested without a window.
type cloudPanel struct {
	mu    sync.Mutex
	state cloudState
	role  cloudRole

	client  *relay.Client
	session relay.Session
	// transport is the ICRL pipe server (nil until injection starts).
	transport *relay.LocalTransport
	bridge    *relay.Bridge
	cancel    context.CancelFunc
	// generation increments per injection session.
	generation uint64
	// lastErr is the most recent user-facing error message.
	lastErr string
	// invite is the current CLB3 invite text (host only).
	invite string
	// settings is the active cloud settings.
	settings cloudSettings
	// nicSelection is the persisted NIC choice.
	nicSelection nicSelection

	// Widgets (nil in headless tests).
	roleCombo     *walk.ComboBox
	relayEdit     *walk.LineEdit
	profileEdit   *walk.LineEdit
	adminEdit     *walk.LineEdit
	saveAdmin     *walk.CheckBox
	inviteEdit    *walk.LineEdit
	createBtn     *walk.PushButton
	rotateBtn     *walk.PushButton
	copyBtn       *walk.PushButton
	joinBtn       *walk.PushButton
	leaveBtn      *walk.PushButton
	injectBtn     *walk.PushButton
	removeBtn     *walk.PushButton
	statusLabel   *walk.Label
	detailLabel   *walk.Label
	errorLabel    *walk.Label
	plaintextNote *walk.Label
}

// cloudConfig builds the inject.Config for the current cloud session. It returns
// an error if the session is not connected or the parameters are invalid.
func (c *cloudPanel) cloudConfig(patch bool) (inject.Config, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.transport == nil {
		return inject.Config{}, errors.New("云会话尚未就绪，请先创建或加入房间")
	}
	params := c.transport.Params()
	role := "host"
	if c.role == cloudRoleGuest {
		role = "client"
	}
	cfg, err := inject.CloudConfig(inject.CloudParams{
		Role: role, Pipe: params.Pipe, Nonce: params.NonceHex(),
		Generation: params.Generation, BrokerPID: params.BrokerPID, Patch: patch,
	})
	if err != nil {
		return cfg, err
	}
	applyNICToInjectConfig(&cfg, c.nicSelection)
	return cfg, cfg.Validate()
}

// setError records a user-facing error and moves the panel to the error state.
func (c *cloudPanel) setError(kind cloudErrorKind, msg string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.state = cloudError
	c.lastErr = msg
}

// statusText renders the current cloud status for the status label.
func (c *cloudPanel) statusText() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch c.state {
	case cloudIdle:
		return "云中继：未连接"
	case cloudCreating:
		return "云中继：正在创建房间…"
	case cloudJoining:
		return "云中继：正在加入房间…"
	case cloudConnected:
		role := "房主"
		if c.role == cloudRoleGuest {
			role = "客机"
		}
		return fmt.Sprintf("云中继：已连接（%s，peer %d）", role, c.session.PeerID)
	case cloudInjecting:
		return "云中继：正在注入…"
	case cloudError:
		return "云中继：出错"
	}
	return "云中继：未知状态"
}

// detailText renders room details (expiry, peers, RTT) for the detail label.
func (c *cloudPanel) detailText() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.client == nil || c.state != cloudConnected && c.state != cloudInjecting {
		return "尚未加入房间"
	}
	snap := c.client.Snapshot()
	var b strings.Builder
	if c.session.RoomExpiresAt > 0 {
		exp := time.Unix(c.session.RoomExpiresAt, 0)
		fmt.Fprintf(&b, "房间到期：%s  ", exp.Format("01-02 15:04"))
	}
	fmt.Fprintf(&b, "本端 peer：%d  房主 peer：%d", c.session.PeerID, c.session.HostPeerID)
	if snap.RTT > 0 {
		fmt.Fprintf(&b, "  RTT：%d ms", snap.RTT.Milliseconds())
	}
	if snap.Reconnected > 0 {
		fmt.Fprintf(&b, "  重连：%d 次", snap.Reconnected)
	}
	if snap.Connected {
		b.WriteString("  状态：在线")
	} else {
		b.WriteString("  状态：重连中")
	}
	return b.String()
}

// cloudPage builds the cloud relay tab page.
func (a *app) cloudPage() TabPage {
	c := &a.cloud
	return page("云中继",
		heading("跨网联机 · 云中继（CVLR v2）"),
		note("云中继经公网服务器转发，适合跨网或没有公网 IPv6 的玩家。协议明文不加密，请只在可信环境使用，邀请只发给可信玩家。"),
		bar(Label{Text: "身份"},
			ComboBox{AssignTo: &c.roleCombo, Model: []string{"房主", "客机"}, MinSize: Size{Width: 96}, OnCurrentIndexChanged: a.cloudRoleChanged},
			Label{Text: "中继地址"},
			LineEdit{AssignTo: &c.relayEdit, StretchFactor: 1, MaxLength: maxBridgeEndpoint, CueBanner: "host:port，例如 43.155.178.217:34800"}),
		bar(Label{Text: "Profile"},
			LineEdit{AssignTo: &c.profileEdit, MinSize: Size{Width: 140}, MaxLength: maxCloudProfileLen, CueBanner: "default"},
			PushButton{Text: "网卡设置", OnClicked: a.showCloudNIC},
			PushButton{Text: "保存设置", OnClicked: a.saveCloudSettings}),
		bar(Label{Text: "开房凭据"},
			LineEdit{AssignTo: &c.adminEdit, StretchFactor: 1, PasswordMode: true, CueBanner: "房主：安装时生成的开房凭据（64 位十六进制）"},
			CheckBox{AssignTo: &c.saveAdmin, Text: "本机保存（明文风险）"}),
		note("开房凭据仅房主需要，来自服务器 /etc/civlink-relay/cloud.env。默认不保存；勾选后以明文存于本机，请注意风险。"),
		bar(PushButton{AssignTo: &c.createBtn, Text: "创建房间", MinSize: Size{Width: 100, Height: 31}, OnClicked: a.cloudCreate},
			PushButton{AssignTo: &c.rotateBtn, Text: "轮换邀请", MinSize: Size{Width: 100, Height: 31}, OnClicked: a.cloudRotate},
			PushButton{AssignTo: &c.copyBtn, Text: "复制邀请", MinSize: Size{Width: 100, Height: 31}, OnClicked: a.cloudCopyInvite}),
		Label{Text: "CLB3 邀请（房主生成后私发给可信好友；客机粘贴到下方）"},
		LineEdit{AssignTo: &c.inviteEdit, StretchFactor: 1, MaxLength: relay.MaxInviteLength + 8, CueBanner: "CLB3-…"},
		bar(PushButton{AssignTo: &c.joinBtn, Text: "加入房间", MinSize: Size{Width: 100, Height: 31}, OnClicked: a.cloudJoin},
			PushButton{AssignTo: &c.leaveBtn, Text: "断开/关闭房间", MinSize: Size{Width: 130, Height: 31}, OnClicked: a.cloudLeave}),
		Label{AssignTo: &c.statusLabel, TextColor: teal, Text: "云中继：未连接"},
		Label{AssignTo: &c.detailLabel, TextColor: dim, Text: "尚未加入房间"},
		Label{AssignTo: &c.errorLabel, TextColor: walk.RGB(180, 40, 40)},
		bar(PushButton{AssignTo: &c.injectBtn, Text: "注入游戏", MinSize: Size{Width: 100, Height: 31}, OnClicked: a.cloudInject},
			PushButton{AssignTo: &c.removeBtn, Text: "移除注入", MinSize: Size{Width: 100, Height: 31}, OnClicked: a.doRemove}),
		Label{AssignTo: &c.plaintextNote, TextColor: dim, Text: "提示：云中继为明文传输，不加密。邀请只授权加入本房间，请勿公开分享。"},
	)
}

// cloudRoleChanged updates the panel role from the combo box.
func (a *app) cloudRoleChanged() {
	if !a.ready || a.cloud.roleCombo == nil {
		return
	}
	a.cloud.mu.Lock()
	if a.cloud.roleCombo.CurrentIndex() == 1 {
		a.cloud.role = cloudRoleGuest
	} else {
		a.cloud.role = cloudRoleHost
	}
	a.cloud.mu.Unlock()
	a.updateCloudControls()
}

// updateCloudControls enables/disables widgets based on the current state.
func (a *app) updateCloudControls() {
	c := &a.cloud
	if !a.ready || c.statusLabel == nil {
		return
	}
	c.mu.Lock()
	state := c.state
	role := c.role
	invite := c.invite
	lastErr := c.lastErr
	c.mu.Unlock()
	idle := state == cloudIdle || state == cloudError
	connected := state == cloudConnected || state == cloudInjecting
	host := role == cloudRoleHost
	if c.createBtn != nil {
		c.createBtn.SetEnabled(idle && host)
	}
	if c.rotateBtn != nil {
		c.rotateBtn.SetEnabled(connected && host)
	}
	if c.copyBtn != nil {
		c.copyBtn.SetEnabled(connected && host && invite != "")
	}
	if c.joinBtn != nil {
		c.joinBtn.SetEnabled(idle && !host)
	}
	if c.leaveBtn != nil {
		c.leaveBtn.SetEnabled(connected)
	}
	if c.injectBtn != nil {
		c.injectBtn.SetEnabled(connected && state != cloudInjecting)
	}
	if c.relayEdit != nil {
		c.relayEdit.SetEnabled(idle)
	}
	if c.profileEdit != nil {
		c.profileEdit.SetEnabled(idle)
	}
	if c.adminEdit != nil {
		c.adminEdit.SetEnabled(idle && host)
	}
	if c.inviteEdit != nil {
		c.inviteEdit.SetReadOnly(host)
	}
	if c.statusLabel != nil {
		c.statusLabel.SetText(c.statusText())
	}
	if c.detailLabel != nil {
		c.detailLabel.SetText(c.detailText())
	}
	if c.errorLabel != nil {
		c.errorLabel.SetText(lastErr)
	}
}

// cloudSettingsFromWidgets reads the current widget values.
func (a *app) cloudSettingsFromWidgets() cloudSettings {
	c := &a.cloud
	s := cloudSettings{}
	if c.relayEdit != nil {
		s.RelayAddr = strings.TrimSpace(c.relayEdit.Text())
	}
	if c.profileEdit != nil {
		s.Profile = strings.TrimSpace(c.profileEdit.Text())
	}
	if s.Profile == "" {
		s.Profile = defaultCloudProfile
	}
	if c.saveAdmin != nil {
		s.SaveAdmin = c.saveAdmin.Checked()
	}
	if c.adminEdit != nil {
		s.Admin = strings.TrimSpace(c.adminEdit.Text())
	}
	return s
}

// saveCloudSettings persists the cloud settings to disk.
func (a *app) saveCloudSettings() {
	s := a.cloudSettingsFromWidgets()
	if err := s.validate(); err != nil {
		a.say("云中继设置无效：" + err.Error())
		return
	}
	path, err := cloudSettingsPath()
	if err != nil {
		a.say(err.Error())
		return
	}
	if err := writeCloudSettings(path, s); err != nil {
		a.say("无法保存云中继设置：" + err.Error())
		return
	}
	a.cloud.mu.Lock()
	a.cloud.settings = s
	a.cloud.mu.Unlock()
	a.say("已保存云中继设置。")
}

// showCloudNIC explains that the NIC selection is shared with the Bridge settings.
func (a *app) showCloudNIC() {
	a.say("网卡选择沿用「旧版 Bridge」中继设置中的固定网卡选项；auto 为系统默认。")
}

// cloudCreate creates a room as host using the admin credential.
func (a *app) cloudCreate() {
	c := &a.cloud
	s := a.cloudSettingsFromWidgets()
	if err := s.validate(); err != nil {
		c.setError(cloudErrOther, err.Error())
		a.updateCloudControls()
		return
	}
	admin, err := parseCredentialHex(s.Admin)
	if err != nil {
		c.setError(cloudErrUnauthorized, "请填写有效的 64 位十六进制开房凭据")
		a.updateCloudControls()
		return
	}
	c.mu.Lock()
	c.state = cloudCreating
	c.role = cloudRoleHost
	c.lastErr = ""
	c.mu.Unlock()
	a.updateCloudControls()

	go func() {
		client, err := relay.Dial(a.ctx, relay.ClientConfig{
			Endpoint: s.RelayAddr, Admin: relay.Credential(admin), NICSelection: a.currentNICSelection().toNICSelection(),
		})
		if err != nil {
			a.post(func() {
				kind, msg := mapCloudError(err)
				c.setError(kind, msg)
				a.updateCloudControls()
			})
			return
		}
		ctx, cancel := context.WithTimeout(a.ctx, 15*time.Second)
		defer cancel()
		session, err := client.CreateRoom(ctx)
		if err != nil {
			client.Close()
			a.post(func() {
				kind, msg := mapCloudError(err)
				c.setError(kind, msg)
				a.updateCloudControls()
			})
			return
		}
		invite, ierr := relay.EncodeInvite(session.Invitation(s.Profile, s.RelayAddr))
		a.post(func() {
			c.mu.Lock()
			c.client = client
			c.session = session
			c.settings = s
			c.state = cloudConnected
			if ierr == nil {
				c.invite = invite
			}
			c.mu.Unlock()
			if c.inviteEdit != nil && ierr == nil {
				c.inviteEdit.SetText(invite)
			}
			if ierr != nil {
				a.say("房间已创建，但生成邀请失败：" + ierr.Error())
			} else {
				a.say("云房间已创建。请把 CLB3 邀请私发给可信好友。")
			}
			a.updateCloudControls()
		})
	}()
}

// cloudRotate rotates the host's join capability and refreshes the invite.
func (a *app) cloudRotate() {
	c := &a.cloud
	c.mu.Lock()
	client := c.client
	s := c.settings
	c.mu.Unlock()
	if client == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(a.ctx, 15*time.Second)
		defer cancel()
		session, err := client.RotateInvite(ctx)
		if err != nil {
			a.post(func() {
				kind, msg := mapCloudError(err)
				c.setError(kind, msg)
				a.updateCloudControls()
			})
			return
		}
		invite, ierr := relay.EncodeInvite(session.Invitation(s.Profile, s.RelayAddr))
		a.post(func() {
			c.mu.Lock()
			c.session = session
			if ierr == nil {
				c.invite = invite
			}
			c.mu.Unlock()
			if c.inviteEdit != nil && ierr == nil {
				c.inviteEdit.SetText(invite)
			}
			a.say("已轮换邀请，旧邀请立即失效。")
			a.updateCloudControls()
		})
	}()
}

// cloudCopyInvite copies the current invite to the clipboard.
func (a *app) cloudCopyInvite() {
	c := &a.cloud
	c.mu.Lock()
	invite := c.invite
	c.mu.Unlock()
	if invite == "" {
		a.say("请先创建房间并生成邀请")
		return
	}
	if walk.Clipboard().SetText(invite) != nil {
		a.say("剪贴板不可用，请手动复制邀请")
		return
	}
	a.say("CLB3 邀请已复制，请私发给可信好友。")
}

// cloudJoin joins a room as guest using a pasted CLB3 invite.
func (a *app) cloudJoin() {
	c := &a.cloud
	text := ""
	if c.inviteEdit != nil {
		text = strings.TrimSpace(c.inviteEdit.Text())
	}
	invite, err := relay.DecodeInvite(text)
	if err != nil {
		kind, msg := mapCloudError(err)
		c.setError(kind, msg)
		a.updateCloudControls()
		return
	}
	c.mu.Lock()
	c.state = cloudJoining
	c.role = cloudRoleGuest
	c.lastErr = ""
	c.mu.Unlock()
	a.updateCloudControls()

	go func() {
		client, err := relay.Dial(a.ctx, relay.ClientConfig{
			Endpoint: invite.RelayEndpoint, Invite: &invite, NICSelection: a.currentNICSelection().toNICSelection(),
		})
		if err != nil {
			a.post(func() {
				kind, msg := mapCloudError(err)
				c.setError(kind, msg)
				a.updateCloudControls()
			})
			return
		}
		ctx, cancel := context.WithTimeout(a.ctx, 15*time.Second)
		defer cancel()
		session, err := client.JoinRoom(ctx, invite)
		if err != nil {
			client.Close()
			a.post(func() {
				kind, msg := mapCloudError(err)
				c.setError(kind, msg)
				a.updateCloudControls()
			})
			return
		}
		a.post(func() {
			c.mu.Lock()
			c.client = client
			c.session = session
			c.state = cloudConnected
			c.mu.Unlock()
			a.say("已加入云房间。请注入游戏后从局域网界面联机。")
			a.updateCloudControls()
		})
	}()
}

// cloudLeave disconnects or closes the room and cleans up the pipe session.
func (a *app) cloudLeave() {
	c := &a.cloud
	c.mu.Lock()
	client := c.client
	transport := c.transport
	cancel := c.cancel
	role := c.role
	c.mu.Unlock()

	// Stop the pipe session first (unloads forwarding) before closing the relay.
	if transport != nil {
		_ = transport.Close()
	}
	if cancel != nil {
		cancel()
	}
	if client != nil {
		if role == cloudRoleHost {
			_ = client.EndRoom()
		} else {
			_ = client.Leave()
		}
		client.Close()
	}
	c.mu.Lock()
	c.client = nil
	c.transport = nil
	c.bridge = nil
	c.cancel = nil
	c.invite = ""
	c.state = cloudIdle
	c.lastErr = ""
	c.mu.Unlock()
	if c.inviteEdit != nil {
		c.inviteEdit.SetText("")
	}
	a.say("云会话已断开，房间已释放。")
	a.updateCloudControls()
}

// cloudInject starts the ICRL pipe server and injects the game with the cloud
// config. It requires an established cloud session.
func (a *app) cloudInject() {
	c := &a.cloud
	c.mu.Lock()
	client := c.client
	state := c.state
	role := c.role
	c.mu.Unlock()
	if client == nil || state != cloudConnected {
		a.say("请先创建或加入云房间")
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

	c.mu.Lock()
	c.generation++
	gen := c.generation
	c.state = cloudInjecting
	c.mu.Unlock()
	a.updateCloudControls()

	go func() {
		params, perr := relay.NewSessionParams(gen, uint32(os.Getpid()))
		if perr != nil {
			a.post(func() {
				c.setError(cloudErrOther, perr.Error())
				a.updateCloudControls()
			})
			return
		}
		transport, terr := relay.OpenLocalTransport(relay.LocalTransportConfig{
			GamePID: g.PID, Params: params, QueueFrames: 256,
		})
		if terr != nil {
			a.post(func() {
				c.setError(cloudErrOther, "启动本机管道失败："+terr.Error())
				a.updateCloudControls()
			})
			return
		}
		snap := client.Snapshot()
		bridge := relay.NewBridge(transport)
		bridge.SetClient(client, snap.PeerID, snap.HostPeerID)
		bctx, bcancel := context.WithCancel(a.ctx)

		roleName := "host"
		if role == cloudRoleGuest {
			roleName = "client"
		}
		cfg, cerr := inject.CloudConfig(inject.CloudParams{
			Role: roleName, Pipe: params.Pipe, Nonce: params.NonceHex(), Generation: params.Generation,
			BrokerPID: params.BrokerPID, Patch: true,
		})
		if cerr == nil {
			cerr = inject.WriteConfig(inject.ConfigPath(g.Exe), cfg)
		}
		if cerr != nil {
			bcancel()
			transport.Close()
			a.post(func() {
				c.setError(cloudErrOther, "写入云注入配置失败："+cerr.Error())
				a.updateCloudControls()
			})
			return
		}
		c.mu.Lock()
		c.transport = transport
		c.bridge = bridge
		c.cancel = bcancel
		c.mu.Unlock()
		go func() { _ = bridge.Start(bctx) }()

		ctx, cancel := context.WithTimeout(a.ctx, 30*time.Second)
		defer cancel()
		out, ierr := inject.Inject(ctx, tool, g.PID)
		a.post(func() {
			if ierr != nil {
				c.setError(cloudErrOther, "注入失败："+out)
				a.updateCloudControls()
				return
			}
			a.say("云注入成功。请从游戏的局域网界面联机。")
			c.mu.Lock()
			c.state = cloudConnected
			c.mu.Unlock()
			a.updateCloudControls()
		})
	}()
}

// initCloud loads persisted cloud settings into the widgets and sets defaults.
func (a *app) initCloud() {
	c := &a.cloud
	c.mu.Lock()
	c.role = cloudRoleHost
	c.mu.Unlock()
	s := defaultCloudSettings()
	if path, err := cloudSettingsPath(); err == nil {
		if loaded, lerr := readCloudSettings(path); lerr == nil {
			s = loaded
		}
	}
	c.mu.Lock()
	c.settings = s
	c.nicSelection = a.currentNICSelection()
	c.mu.Unlock()
	if c.roleCombo != nil {
		c.roleCombo.SetCurrentIndex(0) // 房主
	}
	if c.relayEdit != nil {
		c.relayEdit.SetText(s.RelayAddr)
	}
	if c.profileEdit != nil {
		c.profileEdit.SetText(s.Profile)
	}
	if c.saveAdmin != nil {
		c.saveAdmin.SetChecked(s.SaveAdmin)
	}
	if c.adminEdit != nil && s.SaveAdmin {
		c.adminEdit.SetText(s.Admin)
	}
	a.updateCloudControls()
}

// cloudActive reports whether a cloud session is active (used by shutdown).
func (a *app) cloudActive() bool {
	c := &a.cloud
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.client != nil || c.transport != nil
}

// stopCloudSession tears down any active cloud session on shutdown.
func (a *app) stopCloudSession() bool {
	if !a.cloudActive() {
		return true
	}
	a.cloudLeave()
	return !a.cloudActive()
}
