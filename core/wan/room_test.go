package wan

import (
	"encoding/base64"
	"encoding/json"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func TestInvitation(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	var key [32]byte
	key[3] = 4
	r := Room{Hub: netip.MustParseAddr("8.8.8.8"), Expires: now.Add(time.Hour), secret: key}
	token := r.Code()
	got, e := Parse(token, now)
	if e != nil || got != r {
		t.Fatal("roundtrip failed", e)
	}
	for _, s := range []string{"", token + "A", "CLAN1-abc", "CL2-A" + token[5:13] + "%" + token[14:]} {
		if _, e := Parse(s, now); e == nil {
			t.Fatal("invalid accepted")
		}
	}
	damaged := []byte(token)
	damaged[25] = 'B'
	if token[25] == 'B' {
		damaged[25] = 'C'
	}
	if _, e := Parse(string(damaged), now); e == nil {
		t.Fatal("bad checksum")
	}
	if _, e := Parse(token, r.Expires); e == nil {
		t.Fatal("expired")
	}
	for _, ip := range []string{"127.0.0.1", "192.168.1.2", "0.0.0.0", "224.0.0.1", "169.254.1.1"} {
		r.Hub = netip.MustParseAddr(ip)
		if _, e := Parse(r.Code(), now); e == nil {
			t.Fatal(ip)
		}
	}
}
func TestCredentialAndFlags(t *testing.T) {
	now := time.Now()
	var key [32]byte
	key[0] = 8
	secret := base64.StdEncoding.EncodeToString(key[:])
	v, _ := json.Marshal(map[string]any{"credential_secret": secret, "expiry_unix": now.Add(time.Hour).Unix()})
	r, e := FromHub("8.8.8.8", v, now)
	if e != nil {
		t.Fatal(e)
	}
	for _, i := range []int{0, 9, -1} {
		if _, e := r.Args(i); e == nil {
			t.Fatal("seat")
		}
	}
	args, e := r.Args(3)
	s := strings.Join(args, " ")
	if e != nil || strings.Contains(s, secret) || !strings.Contains(s, "10.216.73.3/24") || !strings.Contains(s, "--no-listener") || !strings.Contains(s, "--secure-mode true") || !strings.Contains(s, "--disable-upnp true") || !strings.Contains(s, "--manual-routes") || !strings.Contains(s, "--accept-dns false") {
		t.Fatal("unsafe engine options")
	}
	if _, e := FromHub("8.8.8.8", []byte("{}"), now); e == nil {
		t.Fatal("missing fields")
	}
}
func TestPeerStatus(t *testing.T) {
	p, e := Status([]byte("[{\"hostname\":\"CL-Hub\",\"cost\":\"p2p\",\"tunnel_proto\":\"quic\",\"lat_ms\":\"290.5\"},{\"ipv4\":\"10.216.73.1\",\"cost\":\"Local\"},{\"ipv4\":\"10.216.73.2\",\"cost\":\"relay(2)\"}]"), 1)
	if e != nil || !p.Online || p.Members != "1、2" || p.Latency != "290.5" {
		t.Fatal(p, e)
	}
	p, _ = Status([]byte("[{\"ipv4\":\"10.216.73.1\",\"cost\":\"Local\"}]"), 1)
	if p.Online {
		t.Fatal("local interface is not a connection")
	}
}

// The zero P2P profile must reproduce the 2.0.3 pure relay baseline byte for
// byte, including the --no-listener assertion that keeps P2P off.
func TestProfileZeroIsBaseline(t *testing.T) {
	now := time.Now()
	var key [32]byte
	key[0] = 8
	secret := base64.StdEncoding.EncodeToString(key[:])
	v, _ := json.Marshal(map[string]any{"credential_secret": secret, "expiry_unix": now.Add(time.Hour).Unix()})
	r, e := FromHub("8.8.8.8", v, now)
	if e != nil {
		t.Fatal(e)
	}
	for _, seat := range []int{1, 3, 8} {
		base, e := r.Args(seat)
		if e != nil {
			t.Fatal(e)
		}
		profile, e := r.ArgsWithProfile(seat, P2PProfile{})
		if e != nil {
			t.Fatal(e)
		}
		if strings.Join(profile, "\x00") != strings.Join(base, "\x00") {
			t.Fatalf("seat %d zero profile differs from Args:\n%s\n%s", seat, base, profile)
		}
		s := strings.Join(profile, " ")
		for _, must := range []string{"--disable-p2p true", "--disable-udp-hole-punching true", "--disable-tcp-hole-punching true", "--disable-sym-hole-punching true", "--disable-ipv6 true", "--no-listener", "--disable-relay-data true", "--stun-servers"} {
			if !strings.Contains(s, must) {
				t.Fatalf("seat %d baseline lost %q: %s", seat, must, s)
			}
		}
		for _, mustNot := range []string{"--latency-first", "--disable-p2p false", "--disable-udp-hole-punching false"} {
			if strings.Contains(s, mustNot) {
				t.Fatalf("seat %d baseline must not contain %q: %s", seat, mustNot, s)
			}
		}
	}
	// Readable spots from the original baseline must not have been lost.
	if !strings.Contains(strings.Join(baseFlagsArgs(t, r, 3), " "), "--peers quic://8.8.8.8:34837") {
		t.Fatal("peer entry missing")
	}
}

func baseFlagsArgs(t *testing.T, r Room, seat int) []string {
	t.Helper()
	args, e := r.Args(seat)
	if e != nil {
		t.Fatal(e)
	}
	return args
}

func testRoom(t *testing.T) Room {
	t.Helper()
	now := time.Now()
	var key [32]byte
	key[0] = 8
	secret := base64.StdEncoding.EncodeToString(key[:])
	v, _ := json.Marshal(map[string]any{"credential_secret": secret, "expiry_unix": now.Add(time.Hour).Unix()})
	r, e := FromHub("8.8.8.8", v, now)
	if e != nil {
		t.Fatal(e)
	}
	return r
}

func flagValue(args []string, name string) (string, bool) {
	for i, s := range args {
		if s == name && i+1 < len(args) {
			return args[i+1], true
		}
	}
	return "", false
}

// Enabling the experimental P2P switch: listener is allowed, P2P and UDP hole
// punching are enabled, latency-first is on, STUN can be pinned, and the
// safety baseline (including --disable-relay-data true) is never relaxed.
func TestProfileP2PArgs(t *testing.T) {
	r := testRoom(t)
	args, e := r.ArgsWithProfile(3, P2PProfile{EnableP2P: true})
	if e != nil {
		t.Fatal(e)
	}
	s := " " + strings.Join(args, " ") + " "
	for _, must := range []string{"--disable-p2p false", "--disable-udp-hole-punching false", "--latency-first true"} {
		if !strings.Contains(s, " "+must+" ") {
			t.Fatalf("P2P profile missing %q: %s", must, s)
		}
	}
	if strings.Contains(s, " --no-listener ") {
		t.Fatalf("P2P profile still has --no-listener: %s", s)
	}
	// Client never relays other peers' data.
	if v, ok := flagValue(args, "--disable-relay-data"); !ok || v != "true" {
		t.Fatalf("client must keep --disable-relay-data true, got %q (%v)", v, ok)
	}
	for _, must := range []string{"--private-mode true", "--secure-mode true", "--disable-upnp true", "--manual-routes", "--accept-dns false", "--tcp-whitelist 65535", "--udp-whitelist 32768-65535", "--disable-sym-hole-punching true", "--disable-tcp-hole-punching true", "--disable-ipv6 true", "--disable-quic-input true", "--disable-kcp-input true", "--mtu 1380"} {
		if !strings.Contains(s, " "+must+" ") {
			t.Fatalf("P2P profile dropped safety flag %q: %s", must, s)
		}
	}
	// Seat-bound flags are unchanged.
	if v, _ := flagValue(args, "--ipv4"); v != "10.216.73.3/24" {
		t.Fatalf("ipv4 = %q", v)
	}
	if v, _ := flagValue(args, "--ipv6"); v != "" {
		t.Fatalf("unexpected ipv6 flag %q", v)
	}
}

func TestProfileSymAndIPv6AndStun(t *testing.T) {
	r := testRoom(t)
	args, e := r.ArgsWithProfile(2, P2PProfile{EnableP2P: true, EnableSymPunch: true, EnableIPv6: true, StunServers: []string{"stun.example.net:3478", "203.0.113.5:3478"}})
	if e != nil {
		t.Fatal(e)
	}
	s := " " + strings.Join(args, " ") + " "
	if !strings.Contains(s, " --disable-sym-hole-punching false ") {
		t.Fatalf("sym punch not enabled: %s", s)
	}
	if !strings.Contains(s, " --disable-ipv6 false ") {
		t.Fatalf("ipv6 not enabled: %s", s)
	}
	for _, server := range []string{"stun.example.net:3478", "203.0.113.5:3478"} {
		if !strings.Contains(s, " "+server+" ") {
			t.Fatalf("stun server %q missing: %s", server, s)
		}
	}
	if v, ok := flagValue(args, "--disable-relay-data"); !ok || v != "true" {
		t.Fatalf("relay data must stay disabled, got %q", v)
	}
	// STUN-only (no P2P) must not silently enable P2P or drop --no-listener.
	args, e = r.ArgsWithProfile(2, P2PProfile{StunServers: []string{"203.0.113.5:3478"}})
	if e != nil {
		t.Fatal(e)
	}
	s = " " + strings.Join(args, " ") + " "
	if !strings.Contains(s, " --no-listener ") || !strings.Contains(s, " --disable-p2p true ") {
		t.Fatalf("STUN-only profile changed the baseline transport: %s", s)
	}
	if !strings.Contains(s, " --stun-servers 203.0.113.5:3478 ") {
		t.Fatalf("stun list missing: %s", s)
	}
}

// The hub role is the only one allowed to relay data for other peers.
func TestHubFlagsRelayData(t *testing.T) {
	r := testRoom(t)
	hub := " " + strings.Join(r.HubFlags(), " ") + " "
	if !strings.Contains(hub, " --disable-relay-data false ") {
		t.Fatalf("hub must allow relay data: %s", hub)
	}
	if !strings.Contains(hub, " --private-mode true ") || !strings.Contains(hub, " --secure-mode true ") {
		t.Fatalf("hub lost baseline safety: %s", hub)
	}
	if strings.Contains(hub, " --disable-relay-data true ") {
		t.Fatalf("hub must not disable relay data: %s", hub)
	}
}

// Unknown seats must still be rejected before any flag is built.
func TestProfileSeatValidation(t *testing.T) {
	r := testRoom(t)
	for _, seat := range []int{0, 9, -1} {
		if _, e := r.ArgsWithProfile(seat, P2PProfile{EnableP2P: true}); e == nil {
			t.Fatalf("seat %d accepted", seat)
		}
	}
}

// A P2P peer row must not be reported as "待确认" (the 2.0.3 blind spot),
// and a row without an address must never be read as a peer.
func TestPeerStatusP2P(t *testing.T) {
	data := []byte(`[{"hostname":"CL-Hub","cost":"p2p","tunnel_proto":"quic","lat_ms":"21.0"},
		{"ipv4":"10.216.73.1","cost":"Local"},
		{"ipv4":"10.216.73.2","cost":"p2p","lat_ms":"8.5"},
		{"ipv4":"10.216.73.3","cost":"relay(2)","tunnel_proto":"udp","lat_ms":"30"},
		{"ipv4":"10.216.73.4","hostname":"PRIVATE","cost":"p2p"}]`)
	p, e := Status(data, 1)
	if e != nil || !p.Online {
		t.Fatal(p, e)
	}
	if p.paths[0] != "本机" || p.paths[1] != "直连" || p.paths[2] != "中继" || p.paths[3] != "直连" {
		t.Fatalf("unexpected paths: %q", p.paths[:4])
	}
	view := p.Text(1)
	if !strings.Contains(view, "2 号 直连") || strings.Contains(view, "待确认") {
		t.Fatal(view)
	}
	// A P2P row that has no address is the hub row itself, not a seat.
	rowWithoutIP := []byte(`[{"cost":"p2p","tunnel_proto":"quic","lat_ms":"21.0"},
		{"ipv4":"10.216.73.1","cost":"Local"},
		{"cost":"p2p"}]`)
	p, e = Status(rowWithoutIP, 1)
	if e != nil || p.Online || p.Members != "1" {
		t.Fatalf("row without address counted as peer: %+v", p)
	}
	for i := 1; i < 8; i++ {
		if p.paths[i] != "" && p.paths[i] != "待确认" {
			t.Fatalf("seat %d got path %q from a row without address", i+1, p.paths[i])
		}
	}
}
