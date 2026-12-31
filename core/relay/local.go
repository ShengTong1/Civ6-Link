package relay

// ICRL is the fixed local framing contract between the Go relay broker and the
// injciv6 DLL (see plan 3.1 and docs/CVLR_V2.md). It is deliberately separate
// from the CVLR v2 wire format: ICRL only crosses the loopback named pipe, while
// CVLR v2 crosses the public UDP relay. This file holds the platform-neutral
// frame codec, session parameters and statistics so both the Windows server and
// the cross-platform stub can share them and be unit tested everywhere.

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
)

const (
	// ICRLMagic is the 4-byte frame magic.
	ICRLMagic = "ICRL"
	// ICRLVersion is the only accepted protocol version.
	ICRLVersion = 1
	// ICRLHeaderSize is the fixed 24-byte network-order header length.
	ICRLHeaderSize = 24
	// ICRLMaxData is the largest ICV6 datagram carried in one Data frame.
	ICRLMaxData = 4116
	// ICRLNonceSize is the 16-byte session nonce written into the DLL config.
	ICRLNonceSize = 16
)

// Frame kinds.
const (
	ICRLHello        byte = 1 // DLL -> Go first frame, payload = 16B nonce
	ICRLReady        byte = 2 // Go -> DLL, payload = localPeer u32 + hostPeer u32
	ICRLData         byte = 3 // payload 1..4116B ICV6 datagram
	ICRLDisconnected byte = 4 // payload 4B reason (may be empty on the wire)
	ICRLPeerGone     byte = 5 // payload 4B peer (Go -> DLL only)
	ICRLError        byte = 6 // payload 4B error code
)

// Channels carried inside Data frames. Channel 0 is game traffic; 1..4 are the
// four discovery indices (idx+1).
const (
	ICRLChannelGame  byte = 0
	ICRLChannelDisc1 byte = 1
	ICRLChannelDisc4 byte = 4
	ICRLMaxChannel   byte = 4
)

// ICRLFrame is a decoded ICRL frame.
type ICRLFrame struct {
	Kind       byte
	Channel    byte
	Flags      byte
	Generation uint64
	Peer       uint32
	Payload    []byte
}

var (
	// ErrICRLWire reports a structurally invalid frame.
	ErrICRLWire = errors.New("ICRL: malformed frame")
	// ErrICRLVersion reports an unsupported protocol version.
	ErrICRLVersion = errors.New("ICRL: unsupported version")
	// ErrLocalQueueFull reports that a Data frame was shed because the DLL side
	// is not draining its pipe fast enough. The session stays open and resumes
	// once the reader catches up; it is a congestion signal, not a terminal
	// error. Control frames have reserved capacity and are only shed when that
	// share is full too.
	ErrLocalQueueFull = errors.New("ICRL: send queue full")
)

// EncodeICRL serialises a frame using the fixed 24-byte network-order header.
// It validates the same structural rules the receiver enforces so tests and
// callers fail early.
func EncodeICRL(f ICRLFrame) ([]byte, error) {
	if err := validateICRL(f); err != nil {
		return nil, err
	}
	raw := make([]byte, ICRLHeaderSize+len(f.Payload))
	copy(raw, ICRLMagic)
	raw[4] = ICRLVersion
	raw[5] = f.Kind
	raw[6] = f.Channel
	raw[7] = f.Flags
	binary.BigEndian.PutUint64(raw[8:16], f.Generation)
	binary.BigEndian.PutUint32(raw[16:20], f.Peer)
	binary.BigEndian.PutUint16(raw[20:22], uint16(len(f.Payload)))
	// raw[22:24] reserved = 0
	copy(raw[ICRLHeaderSize:], f.Payload)
	return raw, nil
}

// DecodeICRLHeader parses a 24-byte header and returns the frame with Payload
// left nil; the caller reads len(Payload) more bytes. The declared length is
// validated against kind/channel rules before any payload is read.
func DecodeICRLHeader(hdr []byte) (ICRLFrame, error) {
	if len(hdr) != ICRLHeaderSize {
		return ICRLFrame{}, ErrICRLWire
	}
	if string(hdr[:4]) != ICRLMagic {
		return ICRLFrame{}, ErrICRLWire
	}
	if hdr[4] != ICRLVersion {
		return ICRLFrame{}, ErrICRLVersion
	}
	if hdr[7] != 0 || binary.BigEndian.Uint16(hdr[22:24]) != 0 {
		return ICRLFrame{}, ErrICRLWire
	}
	f := ICRLFrame{
		Kind:       hdr[5],
		Channel:    hdr[6],
		Flags:      hdr[7],
		Generation: binary.BigEndian.Uint64(hdr[8:16]),
		Peer:       binary.BigEndian.Uint32(hdr[16:20]),
	}
	length := int(binary.BigEndian.Uint16(hdr[20:22]))
	if err := validateICRLPayload(f.Kind, f.Channel, length); err != nil {
		return ICRLFrame{}, err
	}
	f.Payload = make([]byte, length)
	return f, nil
}

// DecodeICRL parses a complete frame (header + payload).
func DecodeICRL(raw []byte) (ICRLFrame, error) {
	if len(raw) < ICRLHeaderSize {
		return ICRLFrame{}, ErrICRLWire
	}
	f, err := DecodeICRLHeader(raw[:ICRLHeaderSize])
	if err != nil {
		return ICRLFrame{}, err
	}
	if len(raw) != ICRLHeaderSize+len(f.Payload) {
		return ICRLFrame{}, ErrICRLWire
	}
	copy(f.Payload, raw[ICRLHeaderSize:])
	return f, nil
}

func validateICRL(f ICRLFrame) error {
	if f.Flags != 0 {
		return ErrICRLWire
	}
	return validateICRLPayload(f.Kind, f.Channel, len(f.Payload))
}

// validateICRLPayload enforces kind/channel/length rules. Hello/Ready/Data are
// the only kinds with a channel; control frames must use channel 0.
func validateICRLPayload(kind, channel byte, length int) error {
	switch kind {
	case ICRLHello:
		if channel != 0 || length != ICRLNonceSize {
			return ErrICRLWire
		}
	case ICRLReady:
		if channel != 0 || length != 8 {
			return ErrICRLWire
		}
	case ICRLData:
		if channel > ICRLMaxChannel || length < 1 || length > ICRLMaxData {
			return ErrICRLWire
		}
	case ICRLDisconnected:
		if channel != 0 || (length != 0 && length != 4) {
			return ErrICRLWire
		}
	case ICRLPeerGone, ICRLError:
		if channel != 0 || length != 4 {
			return ErrICRLWire
		}
	default:
		return ErrICRLWire
	}
	return nil
}

// SessionParams are the per-injection values shared with the DLL config.
type SessionParams struct {
	// Generation increments on every injection/pipe session.
	Generation uint64
	// Nonce is the 16-byte relay_local_nonce (32 lowercase hex in config).
	Nonce [ICRLNonceSize]byte
	// Pipe is the pipe name without the \\.\pipe\ prefix.
	Pipe string
	// BrokerPID is the Go host process PID (relay_broker_pid).
	BrokerPID uint32
}

// NewSessionParams creates a fresh generation/nonce/pipe triple. generation must
// be strictly increasing across sessions; callers persist it and pass the next
// value. A zero generation is bumped to 1.
func NewSessionParams(generation uint64, brokerPID uint32) (SessionParams, error) {
	if generation == 0 {
		generation = 1
	}
	var nonce [ICRLNonceSize]byte
	for nonce == ([ICRLNonceSize]byte{}) {
		if _, err := rand.Read(nonce[:]); err != nil {
			return SessionParams{}, fmt.Errorf("ICRL: nonce entropy: %w", err)
		}
	}
	name, err := randomPipeName()
	if err != nil {
		return SessionParams{}, err
	}
	return SessionParams{Generation: generation, Nonce: nonce, Pipe: name, BrokerPID: brokerPID}, nil
}

// NonceHex returns the 32-character lowercase hex nonce for the DLL config.
func (p SessionParams) NonceHex() string { return hex.EncodeToString(p.Nonce[:]) }

func randomPipeName() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("ICRL: pipe name entropy: %w", err)
	}
	// A leading "civlink-" keeps the name recognisable in a pipe listing while
	// the random suffix makes it unguessable.
	return "civlink-" + hex.EncodeToString(b[:]), nil
}

// ICRLStats are the pipe-session counters exposed for diagnostics.
type ICRLStats struct {
	Connected     bool
	Generation    uint64
	LocalPeer     uint32
	HostPeer      uint32
	SentFrames    uint64
	RecvFrames    uint64
	DroppedFrames uint64 // overflow / queue full
	// DroppedControlFrames counts control frames that could not be queued
	// even from the reserved share (already included in DroppedFrames).
	DroppedControlFrames uint64
	InvalidFrames        uint64 // bad magic/version/kind/channel/length/reserved
	Disconnects          uint64
	LastError            string
}

// Bridge wires an ICRL LocalTransport to a relay.Client. It translates DLL Data
// frames into relay SendICV6 calls and relay RecvICV6 datagrams into Data
// frames, forwards PeerGone events, and stops cleanly when either side closes.
// The pipe-level generation is fixed for the whole session: relay RESUME is
// handled entirely inside the relay.Client, so a brief relay disconnect does not
// rebuild the pipe.
type Bridge struct {
	transport *LocalTransport
	client    *Client
	// localPeer/hostPeer are the relay-assigned peer IDs written into Ready.
	localPeer uint32
	hostPeer  uint32
}

// NewBridge creates a bridge. The transport must already be open; the client may
// be nil until the relay session is established (call SetClient before Start).
func NewBridge(t *LocalTransport) *Bridge { return &Bridge{transport: t} }

// SetClient attaches the relay client and its peer IDs. It must be called before
// Start; the Ready frame carries these IDs.
func (b *Bridge) SetClient(c *Client, localPeer, hostPeer uint32) {
	b.client, b.localPeer, b.hostPeer = c, localPeer, hostPeer
}

// Start runs the bridge until ctx is cancelled or either side closes. It sends
// the Ready frame first (once the client is attached), then pumps frames. It
// returns when the transport or client is done.
func (b *Bridge) Start(ctx context.Context) error {
	if b.client == nil {
		return errors.New("ICRL: bridge requires a relay client")
	}
	// Wait for the DLL handshake, then send Ready.
	if err := b.transport.WaitReady(ctx); err != nil {
		return err
	}
	ready := ICRLFrame{Kind: ICRLReady, Generation: b.transport.Params().Generation}
	ready.Payload = make([]byte, 8)
	binary.BigEndian.PutUint32(ready.Payload[0:4], b.localPeer)
	binary.BigEndian.PutUint32(ready.Payload[4:8], b.hostPeer)
	if err := b.transport.Send(ready); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	first := make(chan error, 1)
	for _, pump := range []func(context.Context) error{b.pumpToRelay, b.pumpToDLL, b.pumpPeerGone} {
		wg.Add(1)
		go func(run func(context.Context) error) {
			defer wg.Done()
			err := run(ctx)
			select {
			case first <- err:
				cancel()
			default:
			}
		}(pump)
	}
	wg.Wait()
	return <-first
}

// pumpToRelay reads Data frames from the DLL and forwards them to the relay.
func (b *Bridge) pumpToRelay(ctx context.Context) error {
	for {
		f, err := b.transport.Recv(ctx)
		if err != nil {
			return err
		}
		switch f.Kind {
		case ICRLData:
			// DLL -> Go: Peer is the destination peer.
			b.client.forwardICV6(f)
		case ICRLDisconnected:
			// The DLL reports it is disconnecting; stop forwarding.
			return ErrClosed
		}
	}
}

// pumpToDLL reads datagrams from the relay and writes Data frames to the DLL.
// A full send queue is congestion, not a terminal condition: the datagram is
// shed (already counted in DroppedFrames by Send) and the pump keeps running so
// the bridge recovers as soon as the DLL drains the pipe again.
func (b *Bridge) pumpToDLL(ctx context.Context) error {
	for {
		d, err := b.client.RecvICV6(ctx)
		if err != nil {
			return err
		}
		f := ICRLFrame{Kind: ICRLData, Channel: d.Channel, Generation: b.transport.Params().Generation, Peer: d.SrcPeer}
		f.Payload = d.Payload
		if err := b.transport.Send(f); err != nil {
			if errors.Is(err, ErrLocalQueueFull) {
				continue
			}
			return err
		}
	}
}

// pumpPeerGone forwards relay PeerGone events to the DLL as ICRLPeerGone frames.
// Control frames have reserved send-queue capacity; a full queue here is still
// congestion (the event is shed and counted) rather than a reason to tear down
// a healthy session.
func (b *Bridge) pumpPeerGone(ctx context.Context) error {
	gone := b.client.PeerGone()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-b.client.Done():
			return ErrClosed
		case peer := <-gone:
			f := ICRLFrame{Kind: ICRLPeerGone, Generation: b.transport.Params().Generation}
			f.Payload = make([]byte, 4)
			binary.BigEndian.PutUint32(f.Payload, peer)
			if err := b.transport.Send(f); err != nil {
				if errors.Is(err, ErrLocalQueueFull) {
					continue
				}
				return err
			}
		}
	}
}
