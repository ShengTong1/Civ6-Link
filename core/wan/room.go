// Package wan configures a single operator-managed, invitation-only EasyTier LAN.
package wan

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"net/netip"
	"strconv"
	"strings"
	"time"
)

const (
	Prefix = "CL2-"
	Device = "CivLink2"
	RPC    = "127.0.0.1:34839"
)

var BadCode = errors.New("需要完整的 CL2 跨网邀请码，请保留大小写。")

type Room struct {
	Hub     netip.Addr
	Expires time.Time
	secret  [32]byte
}

func (r Room) Code() string {
	b := make([]byte, 48)
	addr := r.Hub.As4()
	copy(b, addr[:])
	binary.BigEndian.PutUint64(b[4:], uint64(r.Expires.Unix()))
	copy(b[12:], r.secret[:])
	binary.BigEndian.PutUint32(b[44:], crc32.ChecksumIEEE(b[:44]))
	return Prefix + base64.RawURLEncoding.EncodeToString(b)
}
func Parse(s string, now time.Time) (Room, error) {
	s = strings.TrimSpace(s)
	if len(s) != len(Prefix)+64 || !strings.HasPrefix(s, Prefix) {
		return Room{}, BadCode
	}
	b, e := base64.RawURLEncoding.Strict().DecodeString(s[len(Prefix):])
	if e != nil || len(b) != 48 || binary.BigEndian.Uint32(b[44:]) != crc32.ChecksumIEEE(b[:44]) {
		return Room{}, BadCode
	}
	a := netip.AddrFrom4([4]byte(b[:4]))
	expiry := time.Unix(int64(binary.BigEndian.Uint64(b[4:])), 0)
	r := Room{a, expiry, [32]byte(b[12:44])}
	if !a.IsGlobalUnicast() || a.IsPrivate() || b[0] == 0 || b[0] >= 224 || r.secret == [32]byte{} || expiry.After(now.Add(13*time.Hour)) {
		return Room{}, BadCode
	}
	if !expiry.After(now) {
		return Room{}, errors.New("邀请已过期，请联系房主重新生成。")
	}
	return r, nil
}
func FromHub(ip string, data []byte, now time.Time) (Room, error) {
	var info struct {
		Secret string      `json:"credential_secret"`
		Expiry json.Number `json:"expiry_unix"`
	}
	if json.Unmarshal(data, &info) != nil {
		return Room{}, BadCode
	}
	a, e := netip.ParseAddr(ip)
	if e != nil || !a.Is4() {
		return Room{}, BadCode
	}
	sec, e := base64.StdEncoding.Strict().DecodeString(info.Secret)
	if e != nil || len(sec) != 32 {
		return Room{}, BadCode
	}
	exp, e := info.Expiry.Int64()
	if e != nil {
		return Room{}, BadCode
	}
	return Parse((Room{a, time.Unix(exp, 0), [32]byte(sec)}).Code(), now)
}
func (r Room) CredentialEnv() string {
	return "ET_CREDENTIAL=" + base64.StdEncoding.EncodeToString(r.secret[:])
}
func IP(seat int) string { return fmt.Sprintf("10.216.73.%d", seat) }

// P2PProfile is the experimental EasyTier P2P switch for route A. The zero
// value is the shipped 2.0.3 pure QUIC relay baseline: every flag it adds
// must be byte-for-byte identical to baseFlags below.
//
// The client always keeps --disable-relay-data true; only the cloud hub may
// relay data packets for other peers, and that role is set on the node side
// (see hubFlags), never by a player build.
type P2PProfile struct {
	// EnableP2P turns on EasyTier's automatic P2P / UDP hole punching.
	// It removes --no-listener and sets --disable-p2p false and
	// --disable-udp-hole-punching false.
	EnableP2P bool
	// EnableSymPunch additionally allows the symmetric-NAT birthday punch.
	// Defaults to off: the EasyTier help warns ISPs may block it.
	EnableSymPunch bool
	// EnableIPv6 stops forcing --disable-ipv6 true. Off by default; needs a
	// real IPv6 path before it is useful.
	EnableIPv6 bool
	// StunServers replaces EasyTier's default public STUN list. Empty keeps
	// the baseline's "--stun-servers" (configured but empty = STUN disabled).
	// Values are presumably host:port; no scheme is added here.
	StunServers []string
}

// baseFlags is the 2.0.3 pure QUIC relay baseline, kept verbatim.
const baseFlags = "--network-name CivLink2 --private-mode true --secure-mode true --disable-ipv6 true --disable-upnp true --disable-p2p true --disable-udp-hole-punching true --disable-tcp-hole-punching true --disable-sym-hole-punching true --stun-servers --manual-routes --disable-quic-input true --disable-kcp-input true --accept-dns false --console-log-level error --file-log-level off --no-listener --disable-relay-data true --dev-name CivLink2 --mtu 1380 --tcp-whitelist 65535 --udp-whitelist 32768-65535"

// Args builds the baseline client flags for a seat. It is exactly
// ArgsWithProfile(seat, P2PProfile{}).
func (r Room) Args(seat int) ([]string, error) {
	return r.ArgsWithProfile(seat, P2PProfile{})
}

// ArgsWithProfile builds the client flags. A zero P2PProfile reproduces
// Args(seat) byte for byte; enabling P2P only changes the flags listed in
// P2PProfile and always keeps the safety baseline (private mode, secure
// mode, manual routes, no DNS takeover, no UPnP, port whitelists,
// --disable-relay-data true).
func (r Room) ArgsWithProfile(seat int, p P2PProfile) ([]string, error) {
	if seat < 1 || seat > 8 || !r.Hub.Is4() {
		return nil, BadCode
	}
	flags := strings.Fields(baseFlags)
	if p.EnableP2P || p.EnableSymPunch || p.EnableIPv6 || len(p.StunServers) > 0 {
		flags = applyP2P(flags, p)
	}
	return append(flags, "--hostname", "Player"+strconv.Itoa(seat), "--ipv4", IP(seat)+"/24", "--rpc-portal", RPC, "--rpc-portal-whitelist", "127.0.0.1/32", "--peers", "quic://"+r.Hub.String()+":34837"), nil
}

// applyP2P rewrites the experimental flags on a copy of the baseline.
func applyP2P(base []string, p P2PProfile) []string {
	// flagValue returns the value after "--name" (or the first flag when
	// the value is a separate argument).
	setFlag := func(flags []string, name, value string) []string {
		for i, s := range flags {
			if s == name && i+1 < len(flags) {
				flags[i+1] = value
				return flags
			}
		}
		return append(flags, name, value)
	}
	drop := func(flags []string, name string) []string {
		out := flags[:0]
		for _, s := range flags {
			if s != name {
				out = append(out, s)
			}
		}
		return out
	}
	flags := append([]string(nil), base...)
	if p.EnableP2P {
		flags = drop(flags, "--no-listener")
		flags = setFlag(flags, "--disable-p2p", "false")
		flags = setFlag(flags, "--disable-udp-hole-punching", "false")
		// Low-latency relay path selection only matters once a direct path
		// can exist; harmless in the baseline state, added only with P2P.
		flags = setFlag(flags, "--latency-first", "true")
	}
	if p.EnableSymPunch {
		flags = setFlag(flags, "--disable-sym-hole-punching", "false")
	}
	if p.EnableIPv6 {
		flags = setFlag(flags, "--disable-ipv6", "false")
	}
	if len(p.StunServers) > 0 {
		// Replace the baseline's empty "--stun-servers" with the list.
		out := make([]string, 0, len(flags)+len(p.StunServers))
		for _, s := range flags {
			if s == "--stun-servers" {
				out = append(out, "--stun-servers")
				out = append(out, p.StunServers...)
				continue
			}
			out = append(out, s)
		}
		flags = out
	}
	// --disable-relay-data true stays in every profile: a player node must
	// never relay data for other peers. Only the cloud hub is allowed to.
	return flags
}

// HubFlags returns the flags for the cloud node role: the same room with
// --disable-relay-data false, so the hub can act as the fallback relay.
// It is intentionally not reachable from the desktop client path.
func (r Room) HubFlags() []string {
	flags := strings.Fields(baseFlags)
	for i, s := range flags {
		if s == "--disable-relay-data" && i+1 < len(flags) {
			flags[i+1] = "false"
		}
	}
	return flags
}

type Peers struct {
	Online           bool
	Members, Latency string
	Conflict         bool
	paths            [8]string
}

func Status(data []byte, seat int) (Peers, error) {
	var rows []struct {
		IP      string `json:"ipv4"`
		Host    string `json:"hostname"`
		Cost    string `json:"cost"`
		Latency string `json:"lat_ms"`
		Proto   string `json:"tunnel_proto"`
	}
	if e := json.Unmarshal(data, &rows); e != nil {
		return Peers{}, e
	}
	var p Peers
	p.Latency = "—"
	local, hub := false, false
	var ids []string
	for _, row := range rows {
		if row.Host == "CL-Hub" && row.IP == "" && row.Cost == "p2p" && row.Proto == "quic" {
			hub = true
			if ms, e := strconv.ParseFloat(row.Latency, 64); e == nil && ms >= 0 && ms < 60000 {
				p.Latency = fmt.Sprintf("%.1f", ms)
			}
		}
		if row.Cost == "Local" && row.IP == IP(seat) {
			local = true
		}
	}
	for i := 1; i <= 8; i++ {
		n := 0
		for _, row := range rows {
			if row.IP == IP(i) {
				n++
				switch {
				case row.Cost == "Local" && i == seat:
					p.paths[i-1] = "本机"
				case strings.HasPrefix(row.Cost, "relay("):
					p.paths[i-1] = "中继"
				case row.Cost == "p2p" && row.IP != "":
					// EasyTier 2.7.2 reports a direct (hole-punched) peer
					// with cost "p2p" even when its tunnel_proto is not quic.
					p.paths[i-1] = "直连"
				default:
					p.paths[i-1] = "待确认"
				}
			}
		}
		if n > 0 {
			ids = append(ids, strconv.Itoa(i))
		}
		if n > 1 {
			p.Conflict = true
		}
	}
	p.Members = strings.Join(ids, "、")
	p.Online = local && hub && !p.Conflict
	return p, nil
}

// DirectPeers counts seats whose route is a direct P2P path (not the hub
// entry, not local, not relayed). Used by the experimental P2P fallback: no
// direct peer for the grace window means the hook-punch failed.
func (p Peers) DirectPeers() int {
	n := 0
	for _, route := range p.paths {
		if route == "直连" {
			n++
		}
	}
	return n
}

// Text uses only the local route table. A visible member need not be in a game.
func (p Peers) Text(seat int) string {
	if !p.Online {
		return "等待节点确认…"
	}
	var paths []string
	for i, route := range p.paths {
		if route != "" {
			paths = append(paths, fmt.Sprintf("%d 号 %s", i+1, route))
		}
	}
	hint := "保持连接，在游戏「多人模式 → 局域网」中建房或加入。"
	if seat != 1 && p.paths[0] == "" {
		hint = "等待 1 号房主入网。请先核对邀请和座位。"
	} else if len(paths) == 1 {
		hint = "仅本机可见，等待好友入网。"
	}
	return fmt.Sprintf("已连到私有节点  ·  节点延迟 %s ms  ·  本机 %s\r\n%s\r\n%s", p.Latency, IP(seat), strings.Join(paths, "   /   "), hint)
}

func adapterExpired(since *time.Time, now time.Time, ready bool) bool {
	if ready {
		*since = time.Time{}
		return false
	}
	if since.IsZero() {
		*since = now
	}
	return now.Sub(*since) > 40*time.Second
}
