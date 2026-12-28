package ui

import (
	"civlink/core/bridge"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestBridgeSettingsPersistence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "CivLink", "bridge.json")
	defaults := defaultBridgeSettings()
	if defaults.RelayAddr != bridge.CloudRelayPresetAddr || defaults.RelayToken != 0 ||
		!reflect.DeepEqual(defaults.STUNServers, []string{"stun.l.google.com:19302"}) {
		t.Fatal("unexpected Bridge settings defaults")
	}
	if got, err := readBridgeSettings(path); err != nil || !reflect.DeepEqual(got, defaults) {
		t.Fatal("missing settings did not load defaults")
	}

	s, err := parseBridgeSettings(" [2001:db8::1]:34812 ", " 18446744073709551615 ", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []bridgeSettings{s, defaults} {
		if err := writeBridgeSettings(path, want); err != nil {
			t.Fatal(err)
		}
		if got, err := readBridgeSettings(path); err != nil || !reflect.DeepEqual(got, want) {
			t.Fatal("Bridge settings save or restore defaults failed")
		}
	}
	if err := os.WriteFile(path, []byte(`{"relay":"relay.example.test:34800","token":"fixture-secret"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := readBridgeSettings(path); err == nil || strings.Contains(err.Error(), "fixture-secret") {
		t.Fatal("corrupt settings were accepted or an error exposed their contents")
	}
}

func TestBridgeSettingsValidation(t *testing.T) {
	got, err := parseBridgeSettings("relay.example.test.:65535", "1234", " 127.0.0.1:3478， [::1]:23478,\nstun.example.test:3478 ")
	if err != nil || got.RelayToken != 1234 || !reflect.DeepEqual(got.STUNServers, []string{"127.0.0.1:3478", "[::1]:23478", "stun.example.test:3478"}) {
		t.Fatal("valid settings were rejected or parsed incorrectly")
	}
	tests := []struct {
		name, relay, token, stun string
	}{
		{name: "missing relay"},
		{name: "missing port", relay: "relay.example.test"},
		{name: "wildcard", relay: "0.0.0.0:34800"},
		{name: "zero port", relay: "relay.example.test:0"},
		{name: "overflow port", relay: "relay.example.test:65536"},
		{name: "invalid hostname", relay: "-relay.example.test:34800"},
		{name: "unbracketed IPv6", relay: "2001:db8::1:34800"},
		{name: "zero token", relay: got.RelayAddr, token: "0"},
		{name: "invalid token", relay: got.RelayAddr, token: "CIVLINK_RELAY_TOKEN=1234"},
		{name: "overflow token", relay: got.RelayAddr, token: "18446744073709551616"},
		{name: "invalid STUN", relay: got.RelayAddr, stun: "stun.example.test:3478 stun.example.test:abc"},
		{name: "too many STUN servers", relay: got.RelayAddr, stun: strings.Repeat("stun.example.test:3478 ", maxBridgeSTUN+1)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := parseBridgeSettings(tt.relay, tt.token, tt.stun); err == nil {
				t.Fatal("invalid settings were accepted")
			}
		})
	}
}

func TestBridgeInviteRegistersWithFixedTokenRelay(t *testing.T) {
	const token = 4294967297
	relay, err := bridge.StartRelay("127.0.0.1:0", token)
	if err != nil {
		t.Fatal(err)
	}
	defer relay.Close()
	stun, err := bridge.StartSTUN("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer stun.Close()

	invite, err := newBridgeInvite(bridgeSettings{
		RelayAddr: relay.LocalAddr().String(), RelayToken: token,
		STUNServers: []string{stun.Addr().String()},
	})
	if err != nil {
		t.Fatal(err)
	}
	guestInvite, err := parseBridgeInvite(invite.code())
	if err != nil {
		t.Fatal(err)
	}
	for _, peer := range []struct {
		role   string
		invite bridgeInvite
	}{{bridge.RoleHost, invite}, {bridge.RoleClient, guestInvite}} {
		// Run one peer at a time so the test never punches to interface candidates.
		cfg, _ := bridgeConfigs(peer.role, peer.invite, true)
		cfg.WANBind = "127.0.0.1:0"
		if peer.role == bridge.RoleClient {
			cfg.DataPort, cfg.DiscPortBase, err = bridge.ProbeGuestPorts(cfg.DataPort, cfg.DiscPortBase)
			if err != nil {
				t.Fatal(err)
			}
		}
		b, err := bridge.NewBridge(cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer b.Close()
		if err := b.Start(); err != nil {
			t.Fatal(err)
		}
		for deadline := time.Now().Add(time.Second); b.ReflexiveAddr() == nil; {
			if time.Now().After(deadline) {
				t.Fatalf("%s did not receive a response from the invited STUN server", peer.role)
			}
			time.Sleep(10 * time.Millisecond)
		}
		if err := b.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, registered := relay.Stats(); registered < 2 {
		t.Fatal("fixed-token relay did not register both peers")
	}
}
