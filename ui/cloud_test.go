package ui

import (
	"civlink/core/relay"
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func TestCloudSettingsValidateAndRoundTrip(t *testing.T) {
	s := defaultCloudSettings()
	if s.RelayAddr != "43.155.178.217:34800" || s.Profile != "default" {
		t.Fatalf("unexpected defaults: %+v", s)
	}
	if err := s.validate(); err != nil {
		t.Fatalf("defaults invalid: %v", err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "cloud.json")
	if err := writeCloudSettings(path, s); err != nil {
		t.Fatal(err)
	}
	got, err := readCloudSettings(path)
	if err != nil || got.RelayAddr != s.RelayAddr || got.Profile != s.Profile {
		t.Fatalf("roundtrip: %+v %v", got, err)
	}
	// Missing file yields defaults.
	if d, err := readCloudSettings(filepath.Join(dir, "absent.json")); err != nil || d.RelayAddr != s.RelayAddr {
		t.Fatalf("missing file defaults: %+v %v", d, err)
	}
	// Invalid settings rejected.
	for name, mut := range map[string]func(*cloudSettings){
		"bad addr":    func(s *cloudSettings) { s.RelayAddr = "https://x" },
		"bad profile": func(s *cloudSettings) { s.Profile = "UPPER" },
		"empty prof":  func(s *cloudSettings) { s.Profile = "" },
	} {
		bad := defaultCloudSettings()
		mut(&bad)
		if err := bad.validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestCloudSettingsAdminNotSavedByDefault(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cloud.json")
	s := defaultCloudSettings()
	s.Admin = strings.Repeat("a", 64) // SaveAdmin=false
	if err := writeCloudSettings(path, s); err != nil {
		t.Fatal(err)
	}
	got, err := readCloudSettings(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.Admin != "" || got.SaveAdmin {
		t.Fatalf("admin must not be saved by default: %+v", got)
	}
	// With SaveAdmin, a valid credential is persisted.
	s.SaveAdmin = true
	if err := writeCloudSettings(path, s); err != nil {
		t.Fatal(err)
	}
	got, _ = readCloudSettings(path)
	if got.Admin != s.Admin || !got.SaveAdmin {
		t.Fatalf("admin should be saved when opted in: %+v", got)
	}
	// Invalid credential with SaveAdmin is rejected.
	s.Admin = "nothex"
	if err := writeCloudSettings(path, s); err == nil {
		t.Fatal("invalid admin credential accepted")
	}
}

func TestParseCredentialHex(t *testing.T) {
	key, err := parseCredentialHex(strings.Repeat("ab", 32))
	if err != nil {
		t.Fatal(err)
	}
	if key[0] != 0xab || key[31] != 0xab {
		t.Fatalf("parsed key wrong: %x", key)
	}
	for _, bad := range []string{"", "abc", strings.Repeat("g", 64), strings.Repeat("a", 63)} {
		if _, err := parseCredentialHex(bad); err == nil {
			t.Errorf("accepted bad credential %q", bad)
		}
	}
}

func TestCloudErrorText(t *testing.T) {
	cases := []struct {
		err  error
		want string
	}{
		{relay.CodeUnauthorized, "密钥"},
		{relay.CodeRoomMissing, "不存在"},
		{relay.CodeExpired, "过期"},
		{relay.CodeRoomFull, "房间已满"},
		{relay.CodeVersion, "版本"},
		{relay.CodeRateLimited, "频繁"},
		{relay.CodeOffline, "断开"},
		{relay.ErrInvite, "邀请无效"},
		{context.DeadlineExceeded, "超时"},
		{errors.New("no usable UDP address"), "网卡"},
		{errors.New("private endpoint details"), "无法连接"},
	}
	for _, c := range cases {
		if text := cloudErrorText(c.err); !strings.Contains(text, c.want) || strings.Contains(text, "private endpoint details") {
			t.Errorf("%v: got %q, want text containing %q", c.err, text, c.want)
		}
	}
}

func TestPersistRelayRetainsProfile(t *testing.T) {
	t.Setenv("LOCALAPPDATA", t.TempDir())
	a := &app{cloudSettings: cloudSettings{RelayAddr: defaultCloudEndpoint, Profile: "custom-profile"}}
	if err := a.persistRelay("relay.example.com:34800"); err != nil {
		t.Fatal(err)
	}
	path, err := cloudSettingsPath()
	if err != nil {
		t.Fatal(err)
	}
	got, err := readCloudSettings(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.Profile != "custom-profile" || got.RelayAddr != "relay.example.com:34800" || got.SaveAdmin || got.Admin != "" {
		t.Fatal("relay address did not save independently of profile and credentials")
	}
}
