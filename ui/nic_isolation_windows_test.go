//go:build windows

package ui

import (
	"civlink/core/inject"
	"civlink/core/relay"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestNICPolicySurvivesModeSwitch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nic.json")
	pinned := nicSelection{Mode: "pinned", AdapterID: "{TEST-LAN}", IPv4: "192.0.2.15"}
	if err := saveNICSelection(path, pinned); err != nil {
		t.Fatal(err)
	}
	a := &app{}
	for _, tab := range []int{lanTab, cloudTab, lanTab} {
		a.tabIndex = tab
		sel, err := a.requestNIC(path)
		if err != nil {
			t.Fatal(err)
		}
		if a.usingCloud() {
			if sel != (nicSelection{}) {
				t.Fatalf("cloud inherited saved LAN NIC: %+v", sel)
			}
		} else {
			cfg := inject.DefaultConfig()
			applyNICToInjectConfig(&cfg, sel)
			if sel != pinned || cfg.NICPolicy != "pinned" || cfg.NICAdapterID != pinned.AdapterID || cfg.NICIPv4 != pinned.IPv4 {
				t.Fatalf("LAN pin lost when preparing game configuration: %+v", cfg)
			}
		}
	}
	if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := a.requestNIC(path); err == nil {
		t.Fatal("LAN accepted a damaged NIC preferences file")
	}
	a.tabIndex = cloudTab
	if sel, err := a.requestNIC(path); err != nil || !sel.IsAuto() {
		t.Fatalf("damaged LAN preferences blocked cloud: %+v, %v", sel, err)
	}
}

func TestCloudStartIgnoresInjectedLANPin(t *testing.T) {
	admin := relay.Credential{1}
	server, err := relay.NewServer(relay.ServerConfig{Admin: admin})
	if err != nil {
		t.Fatal(err)
	}
	listener, err := server.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 7*time.Second)
	defer cancel()
	// After a successful CREATE over loopback, EncodeInvite stops the flow
	// because private relay endpoints cannot be put in a cloud invitation.
	// The fake NIC would fail before CREATE if passed to relay.Dial.
	s, err := connectCloud(ctx, startRequest{
		host: true, cloud: true, admin: admin, relayAddr: listener.LocalAddr().String(), profile: defaultCloudProfile,
		nic: nicSelection{Mode: "pinned", AdapterID: "{DOES-NOT-EXIST}"},
	})
	if s != nil || !errors.Is(err, relay.ErrInvite) {
		t.Fatalf("expected loopback CREATE to reach invite validation using Auto: session=%v err=%v", s != nil, err)
	}
}

// The three tabs share one saved NIC pin. Switching LAN -> IPv6 -> cloud -> LAN
// must keep the pin for the direct tabs and leave cloud on Auto.
func TestThreeTabNICPolicyIsolation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nic.json")
	pinned := nicSelection{Mode: "pinned", AdapterID: "{TEST-DUAL}", IPv4: "192.0.2.15", IPv6: "2001:db8::15"}
	if err := saveNICSelection(path, pinned); err != nil {
		t.Fatal(err)
	}
	a := &app{}
	for _, tab := range []int{lanTab, ipv6Tab, cloudTab, ipv6Tab, lanTab} {
		a.tabIndex = tab
		sel, err := a.requestNIC(path)
		if err != nil {
			t.Fatal(err)
		}
		if a.usingCloud() {
			if sel != (nicSelection{}) {
				t.Fatalf("cloud inherited saved NIC: %+v", sel)
			}
			continue
		}
		if sel != pinned {
			t.Fatalf("tab %d lost the saved NIC pin: %+v", tab, sel)
		}
	}
}
