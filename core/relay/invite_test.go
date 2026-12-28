package relay

import (
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestInvite(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	i := Invite{"civlink", "relay.example.com:34800", RoomID{1}, ^uint64(0), Credential{2}, now.Add(time.Hour)}
	code, err := encodeInviteAt(i, now)
	if err != nil {
		t.Fatal(err)
	}
	got, err := decodeInviteAt(code, now)
	if err != nil || got != i {
		t.Fatalf("round trip: %v", err)
	}
	raw, _ := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(code, InvitePrefix))
	for _, body := range []string{
		strings.Replace(string(raw), `"v":3`, `"v":4`, 1),
		strings.Replace(string(raw), `"v":3`, `"v":3,"v":3`, 1),
		strings.Replace(string(raw), `"v":3`, `"V":3`, 1),
		strings.Replace(string(raw), `"v":3`, `"v":3,"admin":"secret"`, 1),
		strings.Replace(string(raw), `"v":3`, `"v":null`, 1),
		strings.Replace(string(raw), `"v":3`, `"v":3,"unexpected":"private"`, 1),
		strings.Replace(string(raw), `"v":3`, `"v":3,"relay_profile":null`, 1),
		string(raw) + "[]",
	} {
		if _, err := decodeInviteAt(InvitePrefix+base64.RawURLEncoding.EncodeToString([]byte(body)), now); err == nil {
			t.Fatal("invalid invitation accepted")
		}
	}
	for _, endpoint := range []string{
		"localhost:34800", "192.168.1.2:34800", "127.0.0.1:34800", "[::1]:34800",
		"100.64.0.1:34800", "[fd00::3]:34800", "[fe80::4%nic]:34800", "relay:34800",
		"relay.local:34800", "relay.example.com:0", "relay.example.com:65536", "relay.example.com:034800",
	} {
		rejected := i
		rejected.RelayEndpoint = endpoint
		if _, err := encodeInviteAt(rejected, now); !errors.Is(err, ErrInvite) {
			t.Errorf("endpoint %q: %v", endpoint, err)
		}
	}
	if _, err := decodeInviteAt(code, i.ExpiresAt); !errors.Is(err, CodeExpired) {
		t.Fatalf("expired invitation: %v", err)
	}
	for _, malformed := range []string{code + "\n", code + "=", strings.Repeat("A", MaxInviteLength+1), "CLB2-" + code} {
		if _, err := decodeInviteAt(malformed, now); !errors.Is(err, ErrInvite) {
			t.Fatalf("malformed encoding: %v", err)
		}
	}
}
