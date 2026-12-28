package ui

import (
	"civlink/core/relay"
	"context"
	"errors"
	"os"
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

func TestMaskCredentialAndInvite(t *testing.T) {
	if maskCredential("") != "" {
		t.Fatal("empty credential should mask to empty")
	}
	m := maskCredential(strings.Repeat("a", 64))
	if strings.Contains(m, "aaaa") || !strings.Contains(m, "64") {
		t.Fatalf("credential mask leaks or misreports: %q", m)
	}
	if maskInvite("") != "" {
		t.Fatal("empty invite should mask to empty")
	}
	inv := maskInvite("CLB3-secretpayload")
	if strings.Contains(inv, "secretpayload") || !strings.HasPrefix(inv, "CLB3-") {
		t.Fatalf("invite mask leaks or loses prefix: %q", inv)
	}
}

func TestMapCloudError(t *testing.T) {
	cases := []struct {
		err  error
		kind cloudErrorKind
	}{
		{relay.CodeUnauthorized, cloudErrUnauthorized},
		{relay.CodeRoomMissing, cloudErrRoomMissing},
		{relay.CodeExpired, cloudErrExpired},
		{relay.CodeRoomFull, cloudErrFull},
		{relay.CodeVersion, cloudErrVersion},
		{relay.CodeRateLimited, cloudErrRateLimited},
		{relay.CodeOffline, cloudErrNetwork},
		{relay.ErrInvite, cloudErrInvite},
		{context.DeadlineExceeded, cloudErrUnreachable},
		{errors.New("dial tcp: connection refused"), cloudErrUnreachable},
		{errors.New("no usable UDP address for the relay"), cloudErrNetwork},
		{errors.New("something odd"), cloudErrOther},
	}
	for _, c := range cases {
		kind, msg := mapCloudError(c.err)
		if kind != c.kind {
			t.Errorf("%v: kind=%d want %d", c.err, kind, c.kind)
		}
		if msg == "" {
			t.Errorf("%v: empty message", c.err)
		}
	}
	if kind, msg := mapCloudError(nil); kind != cloudErrNone || msg != "" {
		t.Fatal("nil error should map to none")
	}
}

func TestCloudConfigRequiresTransport(t *testing.T) {
	c := &cloudPanel{}
	if _, err := c.cloudConfig(true); err == nil {
		t.Fatal("cloudConfig without transport must fail")
	}
}

func TestCloudPanelStatusText(t *testing.T) {
	c := &cloudPanel{state: cloudIdle}
	if !strings.Contains(c.statusText(), "未连接") {
		t.Fatalf("idle status: %q", c.statusText())
	}
	c.state = cloudConnected
	c.role = cloudRoleHost
	c.session = relay.Session{PeerID: 1}
	if !strings.Contains(c.statusText(), "已连接") || !strings.Contains(c.statusText(), "房主") {
		t.Fatalf("connected status: %q", c.statusText())
	}
	c.role = cloudRoleGuest
	c.session = relay.Session{PeerID: 5}
	if !strings.Contains(c.statusText(), "客机") {
		t.Fatalf("guest status: %q", c.statusText())
	}
	c.state = cloudError
	c.lastErr = "boom"
	if !strings.Contains(c.statusText(), "出错") {
		t.Fatalf("error status: %q", c.statusText())
	}
}

func TestCloudActiveAndStop(t *testing.T) {
	a := &app{ctx: context.Background()}
	if a.cloudActive() {
		t.Fatal("fresh app should have no cloud session")
	}
	if !a.stopCloudSession() {
		t.Fatal("stopCloudSession with no session should succeed")
	}
	// A panel with a client pointer counts as active.
	a.cloud.client = &relay.Client{}
	if !a.cloudActive() {
		t.Fatal("client should mark active")
	}
	// Clear without invoking the relay client teardown (a zero Client is not a
	// live session); this only checks the active predicate.
	a.cloud.mu.Lock()
	a.cloud.client = nil
	a.cloud.mu.Unlock()
	if a.cloudActive() {
		t.Fatal("cleared session should be inactive")
	}
}

func TestCloudRoleDefaultHost(t *testing.T) {
	a := &app{ctx: context.Background()}
	a.initCloud() // no widgets: sets defaults only
	if a.cloud.role != cloudRoleHost {
		t.Fatalf("default role should be host, got %d", a.cloud.role)
	}
}

var _ = os.Getenv
