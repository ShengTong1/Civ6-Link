package main

import (
	"civlink/core/bridge"
	cloudrelay "civlink/core/relay"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"
)

func TestParseArgs(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		env  string
		want uint64
		fail bool
	}{
		{name: "default", env: "18446744073709551615", want: ^uint64(0)},
		{name: "override", args: []string{"--token", "8", "--relay-bind", "127.0.0.1:0", "--stun-bind", "[::1]:0"}, env: "7", want: 8},
		{name: "stun only", args: []string{"--relay-bind", "off"}},
		{name: "relay only", args: []string{"--stun-bind", "off"}, env: "7", want: 7},
		{name: "both disabled", args: []string{"--relay-bind", "off", "--stun-bind", "off"}, fail: true},
		{name: "token missing", fail: true},
		{name: "token zero", env: "0", fail: true},
		{name: "token overflow", env: "18446744073709551616", fail: true},
		{name: "token malformed", env: "redact-this-token", fail: true},
		{name: "override empty", args: []string{"--token="}, env: "7", fail: true},
		{name: "invalid port", args: []string{"--relay-bind", "127.0.0.1:65536"}, env: "7", fail: true},
		{name: "invalid IP", args: []string{"--stun-bind", "localhost:3478"}, env: "7", fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := parseArgs(tc.args, tc.env, io.Discard)
			if (err != nil) != tc.fail || cfg.token != tc.want {
				t.Fatalf("token parsed correctly=%t, err=%v", cfg.token == tc.want, err)
			}
			if err != nil && strings.Contains(err.Error(), "redact-this-token") {
				t.Fatal("error contains token")
			}
			if tc.name == "default" && (cfg.relayBind != "0.0.0.0:34800" || cfg.stunBind != "0.0.0.0:3478") {
				t.Fatalf("unexpected default listeners: %s, %s", cfg.relayBind, cfg.stunBind)
			}
		})
	}
}

type logCapture chan string

func (logs logCapture) Write(p []byte) (int, error) {
	logs <- string(p)
	return len(p), nil
}

func TestRelayVersionsOnSamePort(t *testing.T) {
	for _, mode := range []string{"on", "off"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			admin := cloudrelay.Credential{42}
			cfg, err := parseArgs([]string{"--relay-bind=127.0.0.1:0", "--stun-bind=off", "--cloud=" + mode}, "7", io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			adminText := hex.EncodeToString(admin[:])
			if err := cfg.applyCloudEnv(adminText); err != nil {
				t.Fatal(err)
			}
			logs := make(logCapture, 16)
			done := make(chan error, 1)
			go func() { done <- serve(ctx, cfg, slog.New(slog.NewJSONHandler(logs, nil))) }()
			var first string
			select {
			case first = <-logs:
			case err := <-done:
				t.Fatalf("service failed to start: %v", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			var listening struct {
				Endpoint string `json:"relay_udp"`
				Cloud    string `json:"cloud_v2"`
			}
			if err := json.Unmarshal([]byte(first), &listening); err != nil || listening.Endpoint == "" {
				t.Fatal("expected a relay listening log")
			}
			if (mode == "on") != strings.Contains(listening.Cloud, "??????") {
				t.Fatal("startup log omitted cloud mode")
			}
			addr, err := net.ResolveUDPAddr("udp4", listening.Endpoint)
			if err != nil {
				t.Fatal(err)
			}
			dialV1 := func() *net.UDPConn {
				t.Helper()
				c, err := net.DialUDP("udp4", nil, addr)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { c.Close() })
				_ = c.SetDeadline(time.Now().Add(3 * time.Second))
				return c
			}
			sendV1 := func(c *net.UDPConn, kind byte, src, dst uint32, data []byte) {
				t.Helper()
				p, err := bridge.EncodeCVLR(kind, 9, src, dst, 1, data)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := c.Write(p); err != nil {
					t.Fatal(err)
				}
			}
			readV1 := func(c *net.UDPConn) bridge.CVLRPacket {
				t.Helper()
				var b [1500]byte
				n, err := c.Read(b[:])
				if err != nil {
					t.Fatal(err)
				}
				p, err := bridge.DecodeCVLR(b[:n])
				if err != nil {
					t.Fatal(err)
				}
				return p
			}
			left, right := dialV1(), dialV1()
			var token [8]byte
			binary.BigEndian.PutUint64(token[:], 7)
			sendV1(left, bridge.CVLRKindRegister, 1, 0, token[:])
			if p := readV1(left); p.Kind != bridge.CVLRKindRegisterOK {
				t.Fatal("v1 token registration failed")
			}
			cloud, err := cloudrelay.Dial(ctx, cloudrelay.ClientConfig{Endpoint: listening.Endpoint, Admin: admin})
			if err != nil {
				t.Fatal(err)
			}
			defer cloud.Close()
			requestCtx, stop := context.WithTimeout(ctx, 500*time.Millisecond)
			state, err := cloud.CreateRoom(requestCtx)
			stop()
			if mode == "on" && (err != nil || state.PeerID == 0) || mode == "off" && err == nil {
				t.Fatalf("CREATE with cloud=%s: %v", mode, err)
			}
			sendV1(right, bridge.CVLRKindRegister, 2, 0, token[:])
			if p := readV1(right); p.Kind != bridge.CVLRKindRegisterOK {
				t.Fatal("v1 registration failed after v2 request")
			}
			const v1Payload = "v1-payload-redaction-sentinel"
			sendV1(left, bridge.CVLRKindData, 1, 2, []byte(v1Payload))
			if p := readV1(right); p.Kind != bridge.CVLRKindData || p.Src != 1 || string(p.Payload) != v1Payload {
				t.Fatal("v1 forward failed on shared listener")
			}
			const v2Payload = "v2-payload-redaction-sentinel"
			if mode == "on" {
				guest, err := cloudrelay.Dial(ctx, cloudrelay.ClientConfig{Endpoint: listening.Endpoint})
				if err != nil {
					t.Fatal(err)
				}
				defer guest.Close()
				peer, err := guest.JoinRoom(ctx, state.Invitation("test", listening.Endpoint))
				if err != nil {
					t.Fatal(err)
				}
				if err := cloud.SendICV6(peer.PeerID, 0, []byte(v2Payload)); err != nil {
					t.Fatal(err)
				}
				if msg, err := guest.RecvICV6(ctx); err != nil || string(msg.Payload) != v2Payload {
					t.Fatalf("v2 forward failed on shared listener: %v", err)
				}
			}
			cancel()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			final := <-logs
			for _, secret := range []string{adminText, hex.EncodeToString(state.JoinCapability[:]), v1Payload, v2Payload} {
				if strings.Contains(first+final, secret) {
					t.Fatal("credential or payload leaked in relay logs")
				}
			}
		})
	}
}

func TestCloudCredentialConfiguration(t *testing.T) {
	for _, tc := range []struct {
		mode, value      string
		enabled, invalid bool
	}{
		{"auto", "", false, false},
		{"auto", strings.Repeat("5a", 32), true, false},
		{"on", "", false, true},
		{"on", "secret-marker", false, true},
		{"off", "secret-marker", false, false},
	} {
		cfg, err := parseArgs([]string{"--cloud=" + tc.mode}, "7", io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		err = cfg.applyCloudEnv(tc.value)
		if (err != nil) != tc.invalid || (cfg.cloud.Admin != (cloudrelay.Credential{})) != tc.enabled {
			t.Fatalf("unexpected cloud mode outcome for %s", tc.mode)
		}
		if err != nil && tc.value != "" && strings.Contains(err.Error(), tc.value) {
			t.Fatal("cloud credential rendered in parse error")
		}
	}
}
