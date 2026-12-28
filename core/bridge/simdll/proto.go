// Package simdll provides wire-faithful loopback stand-ins for host and guest
// hookdll64.dll OverlayEngine endpoints so M2 Bridge tests exercise the exact
// hp->ep overwrite rules, host MSG_RELAY_DATA forwarding and same_addr() checks
// from native/injciv6 without injecting a real game process.
package simdll

import (
	"encoding/binary"
	"net"
)

const (
	MsgDirectData   byte = 0x01
	MsgRelayData    byte = 0x02
	MsgDiscoverReq  byte = 0x03
	MsgDiscoverResp byte = 0x04
	MsgJoinReq      byte = 0x10
	MsgJoinAck      byte = 0x11
	MsgPeerTable    byte = 0x12
	MsgHeartbeat    byte = 0x13
	MsgHeartbeatAck byte = 0x14
	MsgLeave        byte = 0x15
	MsgP2PPing      byte = 0x16
	MsgP2PPong      byte = 0x17

	HFHostOrigin  byte = 0x01
	HFP2PAllowed  byte = 0x02
	HFLobbyActive byte = 0x04

	PFIsHost     byte = 0x01
	PFP2PCapable byte = 0x02

	JoinOK     byte = 0
	JoinFull   byte = 1
	JoinRejoin byte = 2

	HostVIP uint32 = 0xA9FEFE01
)

var (
	LobbyReq  = [4]byte{0x8D, 0xE8, 0xFC, 0x70}
	LobbyResp = [4]byte{0x59, 0x60, 0x69, 0x9B}
)

// Delivered is one payload handed to the simulated game/lobby application.
type Delivered struct {
	FromVIP uint32
	SrcPort uint16
	Data    []byte
}

func writeHdr(p []byte, typ, flags byte) {
	p[0], p[1], p[2], p[3] = 0x49, 0x43, 0x56, 0x36
	p[4] = 0x5A
	p[5] = 0x02
	p[6] = typ
	p[7] = flags
}

func isOverlay(p []byte) bool {
	return len(p) >= 8 && p[0] == 0x49 && p[1] == 0x43 && p[2] == 0x56 && p[3] == 0x36 && p[4] == 0x5A && p[5] == 0x02
}

func put16(p []byte, v uint16) { binary.BigEndian.PutUint16(p, v) }
func put32(p []byte, v uint32) { binary.BigEndian.PutUint32(p, v) }
func put64(p []byte, v uint64) { binary.BigEndian.PutUint64(p, v) }
func get16(p []byte) uint16    { return binary.BigEndian.Uint16(p) }
func get32(p []byte) uint32    { return binary.BigEndian.Uint32(p) }
func get64(p []byte) uint64    { return binary.BigEndian.Uint64(p) }

func vipInNet(v uint32) bool { return v&0xFFFFFF00 == 0xA9FEFE00 }

// sameAddr mirrors icv6_util.h Endpoint::same_addr: compares family and address
// bytes ONLY, never the port. So any Bridge port on 127.0.0.1 satisfies
// client_game_receive's from_host check as long as host_address is 127.0.0.1.
func sameAddr(a, b *net.UDPAddr) bool {
	if a == nil || b == nil {
		return false
	}
	a4, b4 := a.IP.To4(), b.IP.To4()
	if a4 != nil && b4 != nil {
		return a4.Equal(b4)
	}
	return a.IP.Equal(b.IP)
}

func endpointEqual(a, b *net.UDPAddr) bool {
	return sameAddr(a, b) && a.Port == b.Port
}

func addrBytes4(ip net.IP) [16]byte {
	var out [16]byte
	copy(out[:4], ip.To4())
	return out
}

type peerEntry struct {
	vip          uint32
	addrFamily   byte
	flags        byte
	observedPort uint16
	observedAddr [16]byte
}

func encodePeerEntry(p []byte, e peerEntry) {
	put32(p[0:4], e.vip)
	p[4] = e.addrFamily
	p[5] = e.flags
	put16(p[6:8], e.observedPort)
	copy(p[8:24], e.observedAddr[:])
}

func decodePeerEntry(p []byte) peerEntry {
	var e peerEntry
	e.vip = get32(p[0:4])
	e.addrFamily = p[4]
	e.flags = p[5]
	e.observedPort = get16(p[6:8])
	copy(e.observedAddr[:], p[8:24])
	return e
}
