package ui

import (
	"civlink/core/inject"
	"encoding/json"
	"errors"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// cloudSettings is the persisted cloud-relay configuration. The admin credential
// is deliberately NOT stored here by default: it is a sensitive value the user
// re-enters each session (or opts into local plaintext storage with a warning).
type cloudSettings struct {
	RelayAddr string `json:"relay"`
	Profile   string `json:"profile"`
	// SaveAdmin, when true, keeps the admin credential locally in plaintext
	// next to this file. Default false; the UI warns about the risk.
	SaveAdmin bool `json:"save_admin,omitempty"`
	// Admin is only populated when SaveAdmin is true.
	Admin string `json:"admin,omitempty"`
}

const (
	defaultCloudProfile  = "default"
	defaultCloudEndpoint = "43.155.178.217:34800"
	maxCloudEndpoint     = 260 // host, optional trailing dot, colon, port
	maxCloudProfileLen   = 63
)

func defaultCloudSettings() cloudSettings {
	return cloudSettings{RelayAddr: defaultCloudEndpoint, Profile: defaultCloudProfile}
}

func validCloudEndpoint(value string) bool {
	host, port, err := net.SplitHostPort(value)
	if err != nil || host == "" || len(value) > maxCloudEndpoint {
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

// validCloudProfile reports whether p is a lowercase DNS-label-shaped profile ID.
func validCloudProfile(p string) bool {
	if len(p) == 0 || len(p) > maxCloudProfileLen || p[0] == '-' || p[len(p)-1] == '-' {
		return false
	}
	for _, r := range p {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-') {
			return false
		}
	}
	return true
}

// validate checks the cloud settings. The relay endpoint must be a host:port; the
// profile must be a lowercase DNS label.
func (s cloudSettings) validate() error {
	if !validCloudEndpoint(s.RelayAddr) {
		return errors.New("中继地址须为主机名或 IP 加端口，例如 relay.example.com:34800")
	}
	if !validCloudProfile(s.Profile) {
		return errors.New("profile 须为小写字母、数字或连字符组成的 DNS 标签")
	}
	if s.SaveAdmin && strings.TrimSpace(s.Admin) != "" {
		if _, err := parseCredentialHex(s.Admin); err != nil {
			return errors.New("开房凭据须为 32 字节十六进制（64 位十六进制字符）")
		}
	}
	return nil
}

// parseCredentialHex parses a 64-char hex credential into 32 bytes.
func parseCredentialHex(s string) ([32]byte, error) {
	var key [32]byte
	s = strings.TrimSpace(s)
	if len(s) != 64 {
		return key, errors.New("credential must be 64 hex chars")
	}
	for i := 0; i < 32; i++ {
		hi, err1 := hexNibble(s[2*i])
		lo, err2 := hexNibble(s[2*i+1])
		if err1 != nil || err2 != nil {
			return key, errors.New("credential must be hex")
		}
		key[i] = hi<<4 | lo
	}
	return key, nil
}

func hexNibble(c byte) (byte, error) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', nil
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, nil
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, nil
	}
	return 0, errors.New("not hex")
}

func cloudSettingsPath() (string, error) {
	base, err := os.UserCacheDir()
	if err != nil {
		return "", errors.New("无法定位本机云中继设置目录")
	}
	return filepath.Join(base, "CivLink", "cloud.json"), nil
}

func readCloudSettings(path string) (cloudSettings, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return defaultCloudSettings(), nil
	}
	if err != nil {
		return cloudSettings{}, err
	}
	s := defaultCloudSettings()
	if json.Unmarshal(b, &s) != nil || s.validate() != nil {
		return cloudSettings{}, errors.New("云中继设置无效，请重新填写或恢复默认")
	}
	return s, nil
}

func writeCloudSettings(path string, s cloudSettings) error {
	if err := s.validate(); err != nil {
		return err
	}
	if !s.SaveAdmin {
		s.Admin = ""
	}
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	return inject.WriteConfigBytes(path, append(b, '\n'))
}

func (a *app) loadSettings() {
	a.cloudSettings = defaultCloudSettings()
	path, err := cloudSettingsPath()
	if err == nil {
		var saved cloudSettings
		saved, err = readCloudSettings(path)
		if err == nil {
			a.cloudSettings = saved
		}
	}
	if err != nil {
		a.settingsErr = err
	}
}

func relayEndpoint(text string) (string, error) {
	address := strings.TrimSpace(text)
	if address == "" {
		return defaultCloudEndpoint, nil
	}
	if !validCloudEndpoint(address) {
		return "", errors.New("请输入中继地址和端口，例如 relay.example.com:34800。")
	}
	return address, nil
}

func (a *app) relayChanged() {
	if a.ready && a.usingCloud() && a.issue != nil {
		a.clearStartIssue()
	}
}
func (a *app) relayEdited() {
	if !a.ready || !a.idle() || !a.usingCloud() || !a.host() {
		return
	}
	address, err := relayEndpoint(a.cloud.relay.Text())
	if err == nil {
		err = a.persistRelay(address)
	}
	if err != nil {
		a.issue = err
		a.render()
	}
}

func (a *app) persistRelay(address string) error {
	if a.cloudSettings.RelayAddr == address && a.settingsErr == nil {
		return nil
	}
	// Updating the endpoint writes only the address and profile.
	saved := cloudSettings{RelayAddr: address, Profile: a.cloudSettings.Profile}
	path, err := cloudSettingsPath()
	if err == nil {
		err = writeCloudSettings(path, saved)
	}
	if err != nil {
		return &playIssue{"无法保存中继地址，请检查文件权限。", err}
	}
	a.cloudSettings, a.settingsErr = saved, nil
	return nil
}
