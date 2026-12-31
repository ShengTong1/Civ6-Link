package main

import (
	"bytes"
	cloudrelay "civlink/core/relay"
	"context"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestAdminListenDefaultsOff(t *testing.T) {
	cfg, err := parseArgs(nil, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.adminListen != "" {
		t.Fatalf("management listener must be off by default, got %q", cfg.adminListen)
	}
}

func TestAdminListenRejectsNonLoopback(t *testing.T) {
	for _, addr := range []string{"0.0.0.0:34801", "[::]:34801", "192.168.1.5:34801", "10.0.0.5:34801",
		"8.8.8.8:34801", "example.com:34801", "localhost:34801", "127.0.0.1", "127.0.0.1:0:0"} {
		if _, err := parseArgs([]string{"--admin-listen=" + addr}, io.Discard); err == nil {
			t.Fatalf("non-loopback management address accepted: %q", addr)
		} else if strings.Contains(err.Error(), "CIVLINK_CLOUD_ADMIN") {
			t.Fatalf("error leaked a credential name: %v", err)
		}
	}
	for _, addr := range []string{"127.0.0.1:0", "[::1]:0", "127.0.0.1:34801"} {
		cfg, err := parseArgs([]string{"--admin-listen=" + addr}, io.Discard)
		if err != nil || cfg.adminListen != addr {
			t.Fatalf("loopback management address rejected %q: %v", addr, err)
		}
	}
}

// TestServeStartsAdminListener proves the management listener is only present
// when --admin-listen is configured and serves /v1/health when it is.
func TestServeStartsAdminListener(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	adminKey := cloudrelay.Credential{0x5a, 0x5b}
	cfg, err := parseArgs([]string{"--relay-bind=127.0.0.1:0", "--admin-listen=127.0.0.1:0"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	adminText := hex.EncodeToString(adminKey[:])
	if err := cfg.applyCloudEnv(adminText); err != nil {
		t.Fatal(err)
	}
	logs := make(chan string, 16)
	done := make(chan error, 1)
	go func() { done <- serve(ctx, cfg, slog.New(slog.NewJSONHandler(logCapture(logs), nil))) }()
	var startup string
	for {
		select {
		case line := <-logs:
			if strings.Contains(line, "management interface") {
				startup = line
				goto found
			}
		case err := <-done:
			t.Fatalf("serve failed: %v", err)
		case <-time.After(5 * time.Second):
			t.Fatal("no management listener startup line")
		}
	}
found:
	var entry map[string]any
	if err := json.Unmarshal([]byte(startup), &entry); err != nil {
		t.Fatal(err)
	}
	adminAddr, _ := entry["admin_http"].(string)
	if adminAddr == "" {
		t.Fatalf("startup line missing admin_http: %s", startup)
	}
	host, _, err := net.SplitHostPort(adminAddr)
	if err != nil || host != "127.0.0.1" {
		t.Fatalf("management listener not on loopback: %q", adminAddr)
	}
	resp, err := http.Get("http://" + adminAddr + "/v1/health")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"ok":true`) {
		t.Fatalf("health via management listener: %d %s", resp.StatusCode, body)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("graceful stop: %v", err)
	}
	// The listener is gone after shutdown.
	if _, err := http.Get("http://" + adminAddr + "/v1/health"); err == nil {
		t.Fatal("management listener still reachable after shutdown")
	}
}

func TestRoomsSubcommandOffByDefault(t *testing.T) {
	var out, errOut bytes.Buffer
	// Pick a free loopback port and close it so nothing is listening there.
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	code := runRooms([]string{"--addr", addr}, &out, &errOut)
	if code != 2 {
		t.Fatalf("exit code %d (want 2)", code)
	}
	if !strings.Contains(errOut.String(), "--admin-listen") {
		t.Fatalf("missing off-by-default hint: %s", errOut.String())
	}
	if out.Len() != 0 {
		t.Fatalf("unexpected stdout: %q", out.String())
	}
}

func TestRoomsSubcommandTableAndJSON(t *testing.T) {
	// A stub management endpoint returns a listing with no credentials.
	srv := &http.Server{Addr: "127.0.0.1:0"}
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/rooms" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"rooms":[{"room_id":"0123abcd…","room_id_masked":true,"epoch":7,"members":2,"online":1,"state":"active","capacity":16,"expires_at":"2026-12-31T00:00:00Z","invite_expires_at":"2026-12-31T00:00:00Z"}],"count":1,"truncated":false}`)
	})
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()
	addr := ln.Addr().String()

	var out, errOut bytes.Buffer
	if code := runRooms([]string{"--addr", addr}, &out, &errOut); code != 0 {
		t.Fatalf("table exit %d: %s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "ROOM") || !strings.Contains(out.String(), "0123abcd…") {
		t.Fatalf("table output: %q", out.String())
	}
	out.Reset()
	errOut.Reset()
	if code := runRooms([]string{"--addr", addr, "--json"}, &out, &errOut); code != 0 {
		t.Fatalf("json exit %d: %s", code, errOut.String())
	}
	var decoded map[string]any
	if err := json.Unmarshal(out.Bytes(), &decoded); err != nil || decoded["count"].(float64) != 1 {
		t.Fatalf("json output: %q %v", out.String(), err)
	}
}

func TestRoomsSubcommandRejectsRemoteAddr(t *testing.T) {
	for _, addr := range []string{"8.8.8.8:34801", "192.168.1.5:34801", "example.com:34801", "127.0.0.1"} {
		var out, errOut bytes.Buffer
		if code := runRooms([]string{"--addr", addr}, &out, &errOut); code != 2 {
			t.Fatalf("remote addr %q accepted (exit %d)", addr, code)
		}
	}
}
