package bridge

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"net"
)

// Hole-punch probe/ack frame on the WAN socket (distinct from CVLR "CVLR" and
// STUN magic cookie 0x2112A442). 36 bytes:
//
//	[0:4] "CLBP" | [4] type (1 PROBE, 2 ACK) | [5] 0 | [6:8] 0
//	[8:12] room | [12:16] srcPeerID | [16:20] dstPeerID
//	[20:28] nonce (uint64) | [28:36] HMAC-SHA256(roomKey, bytes[0:28])[:8]
const (
	punchMagic       = "CLBP"
	punchHdrLen      = 36
	punchProbe  byte = 1
	punchAck    byte = 2
)

var ErrBadPunch = errors.New("invalid or unauthenticated CLBP punch frame")

type punchFrame struct {
	typ   byte
	room  uint32
	src   uint32
	dst   uint32
	nonce uint64
}

func roomAuthKey(token uint64, room uint32) []byte {
	var k [12]byte
	binary.BigEndian.PutUint64(k[0:8], token)
	binary.BigEndian.PutUint32(k[8:12], room)
	return k[:]
}

func buildPunch(typ byte, room, src, dst uint32, nonce uint64, key []byte) []byte {
	out := make([]byte, punchHdrLen)
	copy(out[0:4], punchMagic)
	out[4] = typ
	binary.BigEndian.PutUint32(out[8:12], room)
	binary.BigEndian.PutUint32(out[12:16], src)
	binary.BigEndian.PutUint32(out[16:20], dst)
	binary.BigEndian.PutUint64(out[20:28], nonce)
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write(out[:28])
	copy(out[28:36], mac.Sum(nil)[:8])
	return out
}

func parsePunch(buf []byte, wantRoom uint32, key []byte) (punchFrame, error) {
	if len(buf) != punchHdrLen || string(buf[0:4]) != punchMagic {
		return punchFrame{}, ErrBadPunch
	}
	if buf[4] != punchProbe && buf[4] != punchAck {
		return punchFrame{}, ErrBadPunch
	}
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write(buf[:28])
	if !hmac.Equal(mac.Sum(nil)[:8], buf[28:36]) {
		return punchFrame{}, ErrBadPunch
	}
	p := punchFrame{
		typ:   buf[4],
		room:  binary.BigEndian.Uint32(buf[8:12]),
		src:   binary.BigEndian.Uint32(buf[12:16]),
		dst:   binary.BigEndian.Uint32(buf[16:20]),
		nonce: binary.BigEndian.Uint64(buf[20:28]),
	}
	if p.room != wantRoom || p.src == 0 || p.dst == 0 {
		return punchFrame{}, ErrBadPunch
	}
	return p, nil
}

func randNonce64() uint64 {
	var b [8]byte
	_, _ = rand.Read(b[:])
	v := binary.BigEndian.Uint64(b[:])
	if v == 0 {
		v = 1
	}
	return v
}

// Signal payload (innerKindSignal) carries Bridge candidate endpoints for
// hole punching. Compact text format: one "ip:port" per line (max 8).
func encodeCandidates(addrs []*net.UDPAddr) []byte {
	var out []byte
	seen := make(map[string]bool)
	for _, a := range addrs {
		if a == nil || a.Port <= 0 {
			continue
		}
		s := a.String()
		if seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, []byte(s+"\n")...)
		if len(seen) >= 8 {
			break
		}
	}
	return out
}

func decodeCandidates(payload []byte) []*net.UDPAddr {
	var out []*net.UDPAddr
	seen := make(map[string]bool)
	start := 0
	for start <= len(payload) {
		end := start
		for end < len(payload) && payload[end] != '\n' {
			end++
		}
		line := string(payload[start:end])
		if line != "" && !seen[line] {
			seen[line] = true
			if a, err := net.ResolveUDPAddr("udp", line); err == nil && a.Port > 0 && a.IP != nil {
				out = append(out, a)
				if len(out) >= 8 {
					return out
				}
			}
		}
		if end >= len(payload) {
			break
		}
		start = end + 1
	}
	return out
}
