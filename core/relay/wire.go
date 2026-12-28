// Package relay implements the plaintext CivLink CVLR v2 cloud transport.
package relay

import (
	"civlink/core/icv6frame"

	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
)

const (
	Magic           = "CVL2"
	Version         = 2
	HeaderSize      = 28
	TagSize         = 16
	MaxDatagram     = 1232
	ControlChannel  = 255
	MaxChannel      = icv6frame.DiscoveryChannels
	FragmentPayload = icv6frame.DefaultFragPayload
)

type Kind byte

const (
	Create Kind = iota + 1
	Join
	Resume
	OK
	Error
	Ping
	Pong
	Leave
	CloseRoom
	PeerGone
	Data
	RotateInvite
)

type Credential [32]byte
type RoomID [16]byte
type requestID [16]byte

func ParseCredential(s string) (Credential, error) {
	var key Credential
	n, err := hex.Decode(key[:], []byte(s))
	if err != nil || n != len(key) || key == (Credential{}) {
		return Credential{}, errors.New("CVLR v2 requires a nonzero 32-byte hex credential")
	}
	return key, nil
}

func randomCredential() Credential {
	var key Credential
	for key == (Credential{}) {
		if _, err := rand.Read(key[:]); err != nil {
			panic("CVLR v2: system random source failed")
		}
	}
	return key
}

func randomID() (id [16]byte) {
	for id == ([16]byte{}) {
		if _, err := rand.Read(id[:]); err != nil {
			panic("CVLR v2: system random source failed")
		}
	}
	return id
}

func randomEpoch() uint64 {
	for {
		id := randomID()
		if n := be.Uint64(id[:8]); n != 0 {
			return n
		}
	}
}

var (
	ErrWire           = errors.New("CVLR v2: malformed packet")
	ErrVersion        = errors.New("CVLR v2: unsupported version")
	ErrAuthentication = errors.New("CVLR v2: authentication failed")
	be                = binary.BigEndian
)

type Packet struct {
	Kind             Kind
	Channel          byte
	SrcPeer, DstPeer uint32
	Seq              uint64
	Payload          []byte
}

func (p Packet) valid() bool {
	if p.Kind < Create || p.Kind > RotateInvite || p.Seq == 0 || len(p.Payload) > MaxDatagram-HeaderSize-TagSize {
		return false
	}
	if p.Kind == Data {
		return p.Channel <= MaxChannel && len(p.Payload) > 0
	}
	return p.Channel == ControlChannel
}

func mac(key Credential, data []byte) [TagSize]byte {
	digest := hmac.New(sha256.New, key[:])
	digest.Write(data)
	var full [sha256.Size]byte
	var tag [TagSize]byte
	copy(tag[:], digest.Sum(full[:0]))
	return tag
}

func derive(key Credential, label string) Credential {
	digest := hmac.New(sha256.New, key[:])
	digest.Write([]byte("CivLink CVLR v2/" + label))
	var result Credential
	digest.Sum(result[:0])
	return result
}

// Encode adds a 16-byte HMAC-SHA256 tag to a structurally valid packet.
func Encode(p Packet, key Credential) ([]byte, error) {
	if !p.valid() {
		return nil, ErrWire
	}
	raw := make([]byte, HeaderSize+len(p.Payload)+TagSize)
	copy(raw, Magic)
	raw[4], raw[5], raw[6] = Version, byte(p.Kind), p.Channel
	be.PutUint32(raw[8:12], p.SrcPeer)
	be.PutUint32(raw[12:16], p.DstPeer)
	be.PutUint64(raw[16:24], p.Seq)
	be.PutUint16(raw[24:26], uint16(len(p.Payload)))
	copy(raw[HeaderSize:], p.Payload)
	body := raw[:len(raw)-TagSize]
	tag := mac(key, body)
	copy(raw[len(body):], tag[:])
	return raw, nil
}

func parse(raw []byte) (Packet, error) {
	if len(raw) < HeaderSize+TagSize || len(raw) > MaxDatagram || string(raw[:4]) != Magic {
		return Packet{}, ErrWire
	}
	if raw[7] != 0 || be.Uint16(raw[26:28]) != 0 || int(be.Uint16(raw[24:26])) != len(raw)-HeaderSize-TagSize {
		return Packet{}, ErrWire
	}
	p := Packet{
		Kind: Kind(raw[5]), Channel: raw[6], SrcPeer: be.Uint32(raw[8:12]),
		DstPeer: be.Uint32(raw[12:16]), Seq: be.Uint64(raw[16:24]),
		Payload: raw[HeaderSize : len(raw)-TagSize],
	}
	if !p.valid() {
		return Packet{}, ErrWire
	}
	if raw[4] != Version {
		return p, ErrVersion
	}
	return p, nil
}

func verify(raw []byte, key Credential) bool {
	end := len(raw) - TagSize
	tag := mac(key, raw[:end])
	return hmac.Equal(tag[:], raw[end:])
}

// Decode verifies a packet. The returned payload aliases raw.
func Decode(raw []byte, key Credential) (Packet, error) {
	p, err := parse(raw)
	if err == nil && !verify(raw, key) {
		err = ErrAuthentication
	}
	if err != nil {
		return Packet{}, err
	}
	return p, nil
}

type ErrorCode byte

const (
	CodeUnauthorized ErrorCode = iota + 1
	CodeRoomMissing
	CodeExpired
	CodeRoomFull
	CodeVersion
	CodeRateLimited
	CodeInvalid
	CodeOffline
	CodeCookie
)

func (e ErrorCode) Error() string {
	switch e {
	case CodeUnauthorized:
		return "CVLR v2: unauthorized"
	case CodeRoomMissing:
		return "CVLR v2: room missing"
	case CodeExpired:
		return "CVLR v2: room or credential expired"
	case CodeRoomFull:
		return "CVLR v2: room full"
	case CodeVersion:
		return ErrVersion.Error()
	case CodeRateLimited:
		return "CVLR v2: rate limited"
	case CodeInvalid:
		return "CVLR v2: invalid operation"
	case CodeOffline:
		return "CVLR v2: disconnected"
	default:
		return fmt.Sprintf("CVLR v2: error %d", e)
	}
}

const stateSize = 132

// Session identifies a room member and its current association. Keep its
// credentials private. JoinCapability is populated for the host only.
type Session struct {
	RoomID                           RoomID
	RoomEpoch                        uint64
	PeerID, HostPeerID, Generation   uint32
	RoomExpiresAt, InviteExpiresAt   int64 // Unix seconds
	ResumeCapability, JoinCapability Credential
}

func (s Session) body(id requestID) []byte {
	b := make([]byte, stateSize)
	copy(b, id[:])
	copy(b[16:], s.RoomID[:])
	be.PutUint64(b[32:], s.RoomEpoch)
	be.PutUint32(b[40:], s.PeerID)
	be.PutUint32(b[44:], s.HostPeerID)
	be.PutUint32(b[48:], s.Generation)
	be.PutUint64(b[52:], uint64(s.RoomExpiresAt))
	be.PutUint64(b[60:], uint64(s.InviteExpiresAt))
	copy(b[68:], s.ResumeCapability[:])
	copy(b[100:], s.JoinCapability[:])
	return b
}

func decodeState(b []byte) (s Session, err error) {
	if len(b) != stateSize {
		return s, ErrWire
	}
	copy(s.RoomID[:], b[16:32])
	s.RoomEpoch = be.Uint64(b[32:])
	s.PeerID, s.HostPeerID, s.Generation = be.Uint32(b[40:]), be.Uint32(b[44:]), be.Uint32(b[48:])
	s.RoomExpiresAt, s.InviteExpiresAt = int64(be.Uint64(b[52:])), int64(be.Uint64(b[60:]))
	copy(s.ResumeCapability[:], b[68:100])
	copy(s.JoinCapability[:], b[100:])
	if s.RoomID == (RoomID{}) || s.RoomEpoch == 0 || s.PeerID == 0 || s.HostPeerID == 0 || s.Generation == 0 || s.ResumeCapability == (Credential{}) {
		return Session{}, ErrWire
	}
	return s, nil
}
