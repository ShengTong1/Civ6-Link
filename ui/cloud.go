package ui

import (
	"civlink/core/inject"
	"civlink/core/relay"
	"context"
	"errors"
	"os"
	"strings"
	"sync/atomic"
	"time"
)

func cloudErrorText(err error) string {
	var code relay.ErrorCode
	if errors.As(err, &code) {
		switch code {
		case relay.CodeUnauthorized:
			return "开房密钥或邀请无效，请重新获取。"
		case relay.CodeRoomMissing:
			return "房间已结束或不存在，请联系房主。"
		case relay.CodeExpired:
			return "房间或邀请已过期，请联系房主。"
		case relay.CodeRoomFull:
			return "房间已满，请联系房主。"
		case relay.CodeVersion:
			return "服务器需要其他版本的 CivLink，请联系管理员。"
		case relay.CodeRateLimited:
			return "操作太频繁，请稍后重试。"
		case relay.CodeOffline:
			return "服务器连接已断开，请检查网络。"
		}
	}
	switch {
	case errors.Is(err, relay.ErrInvite):
		return "邀请无效，请向房主索取完整的新邀请。"
	case errors.Is(err, relay.ErrVersion):
		return "服务器需要其他版本的 CivLink，请联系管理员。"
	case errors.Is(err, context.DeadlineExceeded):
		return "连接服务器超时，请检查网络和中继地址。"
	}
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "no usable udp") || strings.Contains(msg, "network is unreachable") || strings.Contains(msg, "no route") {
		return "所选网卡无法连接服务器，请检查网络或重选网卡。"
	}
	return "无法连接云中继，请检查网络和中继地址。"
}

func connectCloud(parent context.Context, req startRequest) (*playSession, error) {
	// Cloud uses Windows routing even if the LAN flow saved a pinned NIC.
	cfg := relay.ClientConfig{Endpoint: req.relayAddr, Admin: req.admin}
	if !req.host {
		cfg.Endpoint, cfg.Invite = req.invite.RelayEndpoint, &req.invite
	}
	client, err := relay.Dial(parent, cfg)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(parent, 15*time.Second)
	defer cancel()
	s := &playSession{client: client}
	var room relay.Session
	if req.host {
		room, err = client.CreateRoom(ctx)
		if err == nil {
			s.invite, err = relay.EncodeInvite(room.Invitation(req.profile, req.relayAddr))
			if err != nil {
				_ = client.EndRoom()
			}
		}
	} else {
		_, err = client.JoinRoom(ctx, req.invite)
	}
	if err != nil {
		client.Close()
		return nil, err
	}
	// Keep the role and preferences, never the credentials from the request.
	s.request = startRequest{host: req.host, cloud: true, options: req.options}
	return s, nil
}

func buildCloudInjectConfig(host bool, params relay.SessionParams) (inject.Config, error) {
	role := "client"
	if host {
		role = "host"
	}
	cfg, err := inject.CloudConfig(inject.CloudParams{
		Role: role, Pipe: params.Pipe, Nonce: params.NonceHex(),
		Generation: params.Generation, BrokerPID: params.BrokerPID, Patch: true,
	})
	if err != nil {
		return cfg, err
	}
	cfg.NICPolicy = "auto"
	return cfg, cfg.Validate()
}

var bridgeGeneration atomic.Uint64

func (s *playSession) prepareBridge(parent context.Context, game inject.Game) (inject.Config, error) {
	s.closeBridge()
	params, err := relay.NewSessionParams(bridgeGeneration.Add(1), uint32(os.Getpid()))
	if err != nil {
		return inject.Config{}, err
	}
	cfg, err := buildCloudInjectConfig(s.request.host, params)
	s.request.options.apply(&cfg)
	if err != nil {
		return cfg, err
	}
	// QueueFrames bounds the buffered Data frames per direction; the transport
	// reserves a share of the DLL-bound queue for control frames. A full
	// queue sheds Data frames and counts them in DroppedFrames instead of
	// ending the bridge, so a briefly slow game reader recovers on its own.
	transport, err := relay.OpenLocalTransport(relay.LocalTransportConfig{GamePID: game.PID, Params: params, QueueFrames: 256})
	if err != nil {
		return cfg, err
	}
	s.transport = transport
	bridge := relay.NewBridge(transport)
	snap := s.client.Snapshot()
	bridge.SetClient(s.client, snap.PeerID, snap.HostPeerID)
	ctx, cancel := context.WithCancel(parent)
	s.cancelBridge = cancel
	done := make(chan struct{})
	s.bridgeDone = done
	s.bridgeErr = nil
	go func() { defer close(done); s.bridgeErr = bridge.Start(ctx) }()
	return cfg, nil
}

func (s *playSession) closeBridge() {
	if s.cancelBridge != nil {
		s.cancelBridge()
		s.cancelBridge = nil
	}
	if s.transport != nil {
		_ = s.transport.Close()
		s.transport = nil
	}
	if s.bridgeDone != nil {
		<-s.bridgeDone
		s.bridgeDone = nil
		s.bridgeErr = nil
	}
}
