package relay

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"time"
)

const InvitePrefix = "CLB3-"
const MaxInviteLength = 1024
const inviteVersion = 3

var ErrInvite = errors.New("invalid CLB3 invitation")

type Invite struct {
	RelayProfile, RelayEndpoint string
	RoomID                      RoomID
	RoomEpoch                   uint64
	JoinCapability              Credential
	ExpiresAt                   time.Time
}

type inviteJSON struct {
	Version  int    `json:"v"`
	Profile  string `json:"relay_profile"`
	Endpoint string `json:"relay_endpoint"`
	Room     string `json:"room_id"`
	Epoch    string `json:"room_epoch"`
	Join     string `json:"join_cap"`
	Expires  int64  `json:"expires_at"`
}

func validDNSLabel(s string) bool {
	if len(s) == 0 || len(s) > 63 || s[0] == '-' || s[len(s)-1] == '-' {
		return false
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
			return false
		}
	}
	return true
}

func validEndpoint(endpoint string, public bool) bool {
	host, port, err := net.SplitHostPort(endpoint)
	if err != nil || len(endpoint) > 259 || host == "" {
		return false
	}
	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil || n == 0 || strconv.FormatUint(n, 10) != port {
		return false
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		if ip.Zone() != "" {
			return false
		}
		ip = ip.Unmap()
		return !public || publicIP(ip)
	}
	host = strings.ToLower(host)
	if len(host) > 253 || public && (!strings.Contains(host, ".") || strings.HasSuffix(host, ".localhost") ||
		strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") ||
		strings.HasSuffix(host, ".lan") || strings.HasSuffix(host, ".home.arpa")) {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if !validDNSLabel(label) {
			return false
		}
	}
	// A dotted decimal-looking host must parse as an IP address.
	tld := host[strings.LastIndexByte(host, '.')+1:]
	return strings.IndexFunc(tld, func(c rune) bool { return c >= 'a' && c <= 'z' }) >= 0
}

var cgnat = netip.MustParsePrefix("100.64.0.0/10")

func publicIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	return ip.IsGlobalUnicast() && !ip.IsPrivate() && !cgnat.Contains(ip)
}

func (i Invite) validate(now time.Time, public bool) error {
	if !validDNSLabel(i.RelayProfile) || !validEndpoint(i.RelayEndpoint, public) ||
		i.RoomID == (RoomID{}) || i.RoomEpoch == 0 || i.JoinCapability == (Credential{}) {
		return ErrInvite
	}
	if !time.Unix(i.ExpiresAt.Unix(), 0).After(now) {
		return CodeExpired
	}
	return nil
}

// Invitation constructs an invitation from a host session after CREATE or ROTATE.
func (s Session) Invitation(profile, endpoint string) Invite {
	return Invite{profile, endpoint, s.RoomID, s.RoomEpoch, s.JoinCapability, time.Unix(s.InviteExpiresAt, 0)}
}

func EncodeInvite(i Invite) (string, error) {
	return encodeInviteAt(i, time.Now())
}

func encodeInviteAt(i Invite, now time.Time) (string, error) {
	if err := i.validate(now, true); err != nil {
		return "", err
	}
	raw, err := json.Marshal(inviteJSON{
		inviteVersion, i.RelayProfile, i.RelayEndpoint, hex.EncodeToString(i.RoomID[:]),
		strconv.FormatUint(i.RoomEpoch, 10), base64.RawURLEncoding.EncodeToString(i.JoinCapability[:]),
		i.ExpiresAt.Unix(),
	})
	if err != nil {
		return "", ErrInvite
	}
	return InvitePrefix + base64.RawURLEncoding.EncodeToString(raw), nil
}

func DecodeInvite(code string) (Invite, error) {
	return decodeInviteAt(code, time.Now())
}

func decodeInviteAt(code string, now time.Time) (Invite, error) {
	var i Invite
	if len(code) > MaxInviteLength || !strings.HasPrefix(code, InvitePrefix) {
		return i, ErrInvite
	}
	encoded := code[len(InvitePrefix):]
	raw, err := base64.RawURLEncoding.Strict().DecodeString(encoded)
	if err != nil || base64.RawURLEncoding.EncodeToString(raw) != encoded {
		return i, ErrInvite
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	t, err := decoder.Token()
	if err != nil || t != json.Delim('{') {
		return i, ErrInvite
	}
	var body inviteJSON
	fields := map[string]any{
		"v": &body.Version, "relay_profile": &body.Profile, "relay_endpoint": &body.Endpoint,
		"room_id": &body.Room, "room_epoch": &body.Epoch, "join_cap": &body.Join, "expires_at": &body.Expires,
	}
	for decoder.More() {
		name, err := decoder.Token()
		if err != nil {
			return i, ErrInvite
		}
		field := fields[name.(string)]
		if field == nil || decoder.Decode(field) != nil {
			return i, ErrInvite
		}
		delete(fields, name.(string))
	}
	if _, err := decoder.Token(); err != nil || len(fields) != 0 {
		return i, ErrInvite
	}
	if _, err := decoder.Token(); err != io.EOF {
		return i, ErrInvite
	}
	if body.Version != inviteVersion {
		return i, ErrVersion
	}
	i.RelayProfile, i.RelayEndpoint = body.Profile, body.Endpoint
	if len(body.Room) != 32 {
		return Invite{}, ErrInvite
	}
	if _, err := hex.Decode(i.RoomID[:], []byte(body.Room)); err != nil || hex.EncodeToString(i.RoomID[:]) != body.Room {
		return Invite{}, ErrInvite
	}
	i.RoomEpoch, err = strconv.ParseUint(body.Epoch, 10, 64)
	if err != nil || strconv.FormatUint(i.RoomEpoch, 10) != body.Epoch {
		return Invite{}, ErrInvite
	}
	key, err := base64.RawURLEncoding.Strict().DecodeString(body.Join)
	if err != nil || len(key) != len(i.JoinCapability) || base64.RawURLEncoding.EncodeToString(key) != body.Join {
		return Invite{}, ErrInvite
	}
	copy(i.JoinCapability[:], key)
	i.ExpiresAt = time.Unix(body.Expires, 0).UTC()
	if err := i.validate(now, true); err != nil {
		return Invite{}, err
	}
	return i, nil
}
