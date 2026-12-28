package main

import (
	"io"
	"strings"
	"testing"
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
