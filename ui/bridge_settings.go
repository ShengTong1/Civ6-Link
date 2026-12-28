package ui

import (
	"civlink/core/bridge"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"
)

const (
	maxBridgeEndpoint = 260 // 253-byte hostname, trailing dot, colon, 5-digit port
	maxBridgeSTUN     = 8
)

type bridgeSettings struct {
	RelayAddr   string   `json:"relay"`
	RelayToken  uint64   `json:"token,string,omitempty"`
	STUNServers []string `json:"stun"`
}

func defaultBridgeSettings() bridgeSettings {
	return bridgeSettings{
		RelayAddr:   bridge.CloudRelayPresetAddr,
		STUNServers: []string{"stun.l.google.com:19302"},
	}
}

func validBridgeEndpoint(value string) bool {
	host, port, err := net.SplitHostPort(value)
	if err != nil || host == "" || len(value) > maxBridgeEndpoint {
		return false
	}
	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil || n == 0 {
		return false
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		return ip.Zone() == "" && !ip.IsUnspecified()
	}
	host = strings.TrimSuffix(host, ".")
	if len(host) > 253 || strings.HasPrefix(value, "[") {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, r := range label {
			if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-') {
				return false
			}
		}
	}
	return true
}

func (s bridgeSettings) validate() error {
	if !validBridgeEndpoint(s.RelayAddr) {
		return errors.New("中继地址须为主机名或 IP 加端口，例如 relay.example.com:34800")
	}
	if len(s.STUNServers) > maxBridgeSTUN {
		return fmt.Errorf("STUN 服务器最多可填 %d 个", maxBridgeSTUN)
	}
	for i, endpoint := range s.STUNServers {
		if !validBridgeEndpoint(endpoint) {
			return fmt.Errorf("第 %d 个 STUN 地址须为主机名或 IP 加端口，例如 stun.example.com:3478", i+1)
		}
	}
	return nil
}

func parseBridgeSettings(relay, token, stun string) (bridgeSettings, error) {
	s := bridgeSettings{
		RelayAddr: strings.TrimSpace(relay),
		STUNServers: strings.FieldsFunc(stun, func(r rune) bool {
			return r == ',' || r == '，' || unicode.IsSpace(r)
		}),
	}
	if token = strings.TrimSpace(token); token != "" {
		n, err := strconv.ParseUint(token, 10, 64)
		if err != nil || n == 0 {
			return bridgeSettings{}, errors.New("中继 token 须为服务端 CIVLINK_RELAY_TOKEN 的非零十进制整数（u64）")
		}
		s.RelayToken = n
	}
	return s, s.validate()
}

func bridgeSettingsPath() (string, error) {
	base, err := os.UserCacheDir() // %LOCALAPPDATA% on Windows
	if err != nil {
		return "", errors.New("无法定位本机 Bridge 设置目录")
	}
	return filepath.Join(base, "CivLink", "bridge.json"), nil
}

func readBridgeSettings(path string) (bridgeSettings, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return defaultBridgeSettings(), nil
	}
	if err != nil {
		return bridgeSettings{}, err
	}
	var s bridgeSettings
	if json.Unmarshal(b, &s) != nil || s.validate() != nil {
		return bridgeSettings{}, errors.New("Bridge 设置无效，请在「中继设置」中重新填写或恢复默认")
	}
	return s, nil
}

func writeBridgeSettings(path string, s bridgeSettings) error {
	if err := s.validate(); err != nil {
		return err
	}
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".bridge-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, writeErr := f.Write(append(b, '\n'))
	closeErr := f.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
