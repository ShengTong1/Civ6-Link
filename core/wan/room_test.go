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
