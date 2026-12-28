package main

import (
	cloudrelay "civlink/core/relay"
	"context"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"
)

func TestRelayConfiguration(t *testing.T) {
	cfg, err := parseArgs(nil, io.Discard)
	if err != nil || cfg.relayBind != "0.0.0.0:34800" {
		t.Fatalf("default listener %q: %v", cfg.relayBind, err)
	}
	for _, value := range []string{"", "secret-marker", strings.Repeat("0", 64)} {
		if err := cfg.applyCloudEnv(value); err == nil || (value != "" && strings.Contains(err.Error(), value)) {
			t.Fatal("invalid credential was accepted or included in error")
		}
	}
	if err := cfg.applyCloudEnv(strings.Repeat("5a", 32)); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"--relay-bind=off"}, {"--relay-bind=localhost:34800"}, {"extra"}} {
		if _, err := parseArgs(args, io.Discard); err == nil {
			t.Fatalf("invalid arguments accepted: %v", args)
		}
	}
}

type logCapture chan string

func (logs logCapture) Write(p []byte) (int, error) {
	logs <- string(p)
	return len(p), nil
}

func TestRelayLoopback(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	admin := cloudrelay.Credential{42}
	cfg, err := parseArgs([]string{"--relay-bind=127.0.0.1:0"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	adminText := hex.EncodeToString(admin[:])
	if err := cfg.applyCloudEnv(adminText); err != nil {
		t.Fatal(err)
	}
	logs := make(logCapture, 4)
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
		Endpoint string
		Cloud    string
	}
	// Read the public JSON fields independently of the human-readable message.
	var startup map[string]string
	if err := json.Unmarshal([]byte(first), &startup); err != nil {
		t.Fatal(err)
	}
	listening.Endpoint, listening.Cloud = startup["relay_udp"], startup["cloud_v2"]
	if listening.Endpoint == "" || !strings.Contains(listening.Cloud, "plaintext") {
		t.Fatal("startup log omitted listener or plaintext warning")
	}
	udp, err := net.Dial("udp4", listening.Endpoint)
	if err != nil {
		t.Fatal(err)
	}
	defer udp.Close()
	// An unrecognized protocol is counted and silently dropped.
	if _, err := udp.Write([]byte("CVLR")); err != nil {
		t.Fatal(err)
	}
	if err := udp.SetReadDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	var reply [256]byte
	if _, err := udp.Read(reply[:]); err == nil {
		t.Fatal("unexpected reply to an unknown packet")
	} else if e, ok := err.(net.Error); !ok || !e.Timeout() {
		t.Fatal(err)
	}

	host, err := cloudrelay.Dial(ctx, cloudrelay.ClientConfig{Endpoint: listening.Endpoint, Admin: admin})
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	state, err := host.CreateRoom(ctx)
	if err != nil {
		t.Fatal(err)
	}
	guest, err := cloudrelay.Dial(ctx, cloudrelay.ClientConfig{Endpoint: listening.Endpoint})
	if err != nil {
		t.Fatal(err)
	}
	defer guest.Close()
	peer, err := guest.JoinRoom(ctx, state.Invitation("test", listening.Endpoint))
	if err != nil {
		t.Fatal(err)
	}
	const payload = "payload-redaction-sentinel"
	if err := host.SendICV6(peer.PeerID, 0, []byte(payload)); err != nil {
		t.Fatal(err)
	}
	if msg, err := guest.RecvICV6(ctx); err != nil || string(msg.Payload) != payload {
		t.Fatalf("forward failed: %v", err)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	final := <-logs
	var stats struct {
		Cloud cloudrelay.ServerStats `json:"cloud_v2"`
	}
	if err := json.Unmarshal([]byte(final), &stats); err != nil || stats.Cloud.Malformed != 1 {
		t.Fatalf("unknown packet not counted: %+v, %v", stats.Cloud, err)
	}
	for _, secret := range []string{adminText, hex.EncodeToString(state.JoinCapability[:]), payload} {
		if strings.Contains(first+final, secret) {
			t.Fatal("credential or payload leaked in relay logs")
		}
	}
}
