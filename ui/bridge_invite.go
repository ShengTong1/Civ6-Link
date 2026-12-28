package ui

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"strings"
)

const (
	bridgeInvitePrefix = "CLB2-"
	maxBridgeInvite    = 4096 // Enough for a maximum-length relay and eight STUN endpoints.
)

type bridgeInvite struct {
	Room uint32 `json:"room"`
	bridgeSettings
}

func newBridgeInvite(settings bridgeSettings) (bridgeInvite, error) {
	if err := settings.validate(); err != nil {
		return bridgeInvite{}, err
	}
	if settings.RelayToken == 0 {
		return bridgeInvite{}, errors.New("请先在「中继设置」中填写服务端 CIVLINK_RELAY_TOKEN")
	}
	for {
		var b [4]byte
		if _, err := rand.Read(b[:]); err != nil {
			return bridgeInvite{}, err
		}
		if room := binary.BigEndian.Uint32(b[:]); room != 0 {
			return bridgeInvite{Room: room, bridgeSettings: settings}, nil
		}
	}
}

func (i bridgeInvite) code() string {
	b, _ := json.Marshal(i) // Only integer, string and string slice fields.
	return bridgeInvitePrefix + base64.RawURLEncoding.EncodeToString(b)
}

func parseBridgeInvite(code string) (bridgeInvite, error) {
	code = strings.TrimSpace(code)
	if strings.HasPrefix(code, "CLB1-") {
		return bridgeInvite{}, errors.New("旧版 CLB1 邀请缺少服务器设置，请让房主更新 CivLink 并重新生成 CLB2 邀请")
	}
	encoded, ok := strings.CutPrefix(code, bridgeInvitePrefix)
	var i bridgeInvite
	if ok && len(code) <= maxBridgeInvite && !strings.ContainsAny(encoded, "\r\n") {
		if b, err := base64.RawURLEncoding.Strict().DecodeString(encoded); err == nil &&
			json.Unmarshal(b, &i) == nil && i.Room != 0 && i.RelayToken != 0 && i.validate() == nil {
			return i, nil
		}
	}
	return bridgeInvite{}, errors.New("Bridge 邀请无效，请粘贴房主生成的完整 CLB2 邀请")
}
