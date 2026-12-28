package ui

import (
	"civlink/core/bridge"
	"civlink/core/inject"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestBridgePreferenceAndDirectConfig(t *testing.T) {
	dir := t.TempDir()
	pref := filepath.Join(dir, "bridge.txt")
	if readBridgePref(pref) {
		t.Fatal("Bridge enabled without preferences")
	}

	tests := []struct {
		role    string
		host    bool
		address string
		want    string
		patch   bool
	}{
		{role: "client", address: "  example.com  ", want: "example.com", patch: true},
		{role: "host", host: true, address: "ignored", patch: false},
	}
	for _, tt := range tests {
		t.Run(tt.role, func(t *testing.T) {
			cfg, err := directInjectConfig(tt.host, tt.address, tt.patch)
			if err != nil {
				t.Fatal(err)
			}
			path := inject.ConfigPath(filepath.Join(dir, "CivilizationVI.exe"))
			if err := inject.WriteConfig(path, cfg); err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			want := fmt.Sprintf(`{
  "version": 2,
  "role": %q,
  "mode": "auto",
  "host_address": %q,
  "host_port": 62056,
  "game_port": 62056,
  "discovery_port_base": 62900,
  "enable_p2p": true,
  "enable_engine_patch": %t,
  "vlan_broadcast_fanout": true,
  "mtu_clamp_1200": false,
  "log_level": 2,
  "config_seq": 0
}
`, tt.role, tt.want, tt.patch)
			if string(got) != want {
				t.Fatalf("direct JSON changed:\n%s", got)
			}
		})
	}
	for _, enabled := range []bool{true, false} {
		if err := writeBridgePref(pref, enabled); err != nil {
			t.Fatal(err)
		}
		if got := readBridgePref(pref); got != enabled {
			t.Fatalf("preference after write = %v, want %v", got, enabled)
		}
	}
	if err := os.WriteFile(pref, []byte("unknown"), 0600); err != nil {
		t.Fatal(err)
	}
	if readBridgePref(pref) {
		t.Fatal("unknown preference enabled Bridge")
	}
}

func TestBridgeInvite(t *testing.T) {
	settings := bridgeSettings{
		RelayAddr: "relay.example.test:34812", RelayToken: ^uint64(0),
		STUNServers: []string{"[2001:db8::2]:3478", "stun.example.test:5349"},
	}
	invite, err := newBridgeInvite(settings)
	if err != nil {
		t.Fatal(err)
	}
	if invite.Room == 0 || !reflect.DeepEqual(invite.bridgeSettings, settings) {
		t.Fatal("invite replaced the server settings or omitted the room")
	}
	code := invite.code()
	if got, err := parseBridgeInvite("\r\n " + code + "\t "); err != nil || !reflect.DeepEqual(got, invite) {
		t.Fatal("generated invitation did not round trip")
	}
	if _, err := parseBridgeInvite("CLB1-AAAAAQAAAAAAAAAC"); err == nil || !strings.Contains(err.Error(), "重新生成 CLB2") {
		t.Fatal("legacy invitation did not report migration instructions")
	}
	if _, err := newBridgeInvite(defaultBridgeSettings()); err == nil || !strings.Contains(err.Error(), "CIVLINK_RELAY_TOKEN") {
		t.Fatal("default settings permitted generation without a server token")
	}
	invalidAddr := invite
	invalidAddr.RelayAddr = "https://relay.example.test:34812"
	invalidSTUN := invite
	invalidSTUN.STUNServers = []string{"stun.example.test:0"}
	noToken := invite
	noToken.RelayToken = 0
	for _, code := range []string{
		"", "CLB3-" + strings.TrimPrefix(code, bridgeInvitePrefix), code[:len(code)-1], code + "=",
		code[:8] + "\n" + code[9:], code[:8] + "!" + code[9:],
		(bridgeInvite{bridgeSettings: settings}).code(), noToken.code(), invalidAddr.code(), invalidSTUN.code(),
		bridgeInvitePrefix + strings.Repeat("a", maxBridgeInvite),
	} {
		if _, err := parseBridgeInvite(code); err == nil {
			t.Fatal("accepted malformed invitation")
		}
	}
}

func TestBridgeDLLPresets(t *testing.T) {
	invite := bridgeInvite{Room: 42, bridgeSettings: bridgeSettings{
		RelayAddr: "relay.example.test:35000", RelayToken: 78, STUNServers: []string{"192.0.2.17:3478"},
	}}
	for _, role := range []string{bridge.RoleClient, bridge.RoleHost} {
		t.Run(role, func(t *testing.T) {
			cfg, dll := bridgeConfigs(role, invite, false)
			if cfg.Role != role || cfg.Room != invite.Room || cfg.RelayToken != invite.RelayToken ||
				cfg.RelayAddr != invite.RelayAddr || !reflect.DeepEqual(cfg.STUNServers, invite.STUNServers) ||
				cfg.WANBind != ":0" || !cfg.RequireRelay || !cfg.HolePunch ||
				cfg.DataBind != "127.0.0.1" || cfg.DataPort != 46300 || cfg.DiscPortBase != 46301 {
				t.Fatalf("unexpected %s Bridge configuration", role)
			}
			want := bridge.HostBridgeDLLConfig()
			if role == bridge.RoleClient {
				want = bridge.GuestBridgeDLLConfig(46300)
			}
			want.EnableEnginePatch = false
			wantJSON, err := json.Marshal(want)
			if err != nil {
				t.Fatal(err)
			}
			if err := dll.Validate(); err != nil {
				t.Fatal(err)
			}
			got, err := json.Marshal(dll)
			if err != nil || string(got) != string(wantJSON) {
				t.Fatalf("DLL config = %s, want %s: %v", got, wantJSON, err)
			}
			if role == bridge.RoleClient {
				dll.BridgeDiscoveryBase = 62057
				if dll.Validate() == nil {
					t.Fatal("accepted a reserved Bridge discovery port")
				}
			}
		})
	}
}

func TestBridgeConfigRollback(t *testing.T) {
	dir := t.TempDir()
	const original = "{ \"role\": \"host\", \"unknown\": true }\r\n"
	path := filepath.Join(dir, inject.ConfigFile)
	for _, exists := range []bool{false, true} {
		if exists {
			if err := os.WriteFile(path, []byte(original), 0600); err != nil {
				t.Fatal(err)
			}
		}
		restore, err := captureInjectConfig(path)
		if err != nil {
			t.Fatal(err)
		}
		_, dll := bridgeConfigs(bridge.RoleClient, bridgeInvite{}, true)
		if err := inject.WriteConfig(path, dll); err != nil {
			t.Fatal(err)
		}
		if err := restore(); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(path)
		if exists && (err != nil || string(got) != original) {
			t.Fatalf("original config = %q, err = %v", got, err)
		}
		if !exists && !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("new config remains after rollback: %v", err)
		}
	}
}

func TestBridgeRouteSwitchStopsInOrderAndRetries(t *testing.T) {
	old := routePrefPathVar
	routePrefPathVar = filepath.Join(t.TempDir(), "route.txt")
	t.Cleanup(func() { routePrefPathVar = old })
	a := &app{ctx: context.Background(), route: routeB}
	a.sample = func() routeState { return routeState{} }
	var steps []string
	fail := true
	a.play.bridgeSession = &bridgeInjection{
		closeBridge: func() error { steps = append(steps, "close"); return nil },
		unload: func(context.Context) error {
			steps = append(steps, "unload")
			if fail {
				return errors.New("fixture unload failed")
			}
			return nil
		},
		restore: func() error { steps = append(steps, "restore"); return nil },
	}

	a.play.injecting = true
	if a.setRoute(routeA) || a.guardRoute(routeA) || len(steps) != 0 {
		t.Fatal("route A allowed or cleanup attempted during Bridge startup")
	}
	a.play.injecting = false
	if a.guardRoute(routeA) || a.setRoute(routeA) || a.route != routeB {
		t.Fatal("route A allowed with pending Bridge cleanup")
	}
	if !reflect.DeepEqual(steps, []string{"close", "unload"}) {
		t.Fatalf("steps after failure = %v", steps)
	}
	fail = false
	if !a.setRoute(routeA) || a.route != routeA || !a.guardRoute(routeA) {
		t.Fatal("route A blocked after successful cleanup")
	}
	if !reflect.DeepEqual(steps, []string{"close", "unload", "unload", "restore"}) {
		t.Fatalf("steps after retry = %v", steps)
	}
}
