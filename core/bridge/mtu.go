package bridge

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"time"
)

// Inner Bridge fragment envelope (carried inside a CVLR DATA payload, or sent
// verbatim inside a CVLR DATA frame over a direct P2P socket). 24-byte header:
//
//	[0:2]  magic "CB" | [2] inner version 1 | [3] innerKind | [4] channel
//	[5]    flags (0) | [6:8] fragIdx | [8:10] fragCount | [10:14] msgID
//	[14:18] totalLen (original datagram bytes) | [18:22] sessionID | [22:24] fragStep
//
// channel == 0 is game session traffic; channel == 1+discIdx carries discovery
// traffic for discIdx in 0..ClientDiscPortCount-1.
const (
	InnerMagic0       = 'C'
	InnerMagic1       = 'B'
	InnerVersion byte = 1
	InnerHdrLen       = 24

	InnerKindData   byte = 1
	InnerKindSignal byte = 2

	ChannelGame byte = 0

	DefaultFragPayload = 1200 // 24 (CVLR) + 24 (inner) + 1200 = 1248B on wire (< 1350B)
	MaxFragmentsPerMsg = 64
	MaxPendingMessages = 128
)

var (
	ErrPayloadTooLarge     = errors.New("ICV6 datagram exceeds 4116-byte maximum; refusing to truncate")
	ErrBadInnerFrame       = errors.New("malformed Bridge inner frame")
	ErrFragmentMismatch    = errors.New("inconsistent fragment metadata; dropped assembly")
	ErrReassemblyPeerLimit = errors.New("too many pending assemblies for peer")
	ErrFragmentConflict    = errors.New("conflicting duplicate fragment payload")
)

func ChannelDisc(discIdx int) byte { return byte(1 + discIdx) }

// FragmentInner splits payload into lossless inner fragment frames. Payloads
// larger than MaxICV6Datagram are rejected with ErrPayloadTooLarge, never cut.
func FragmentInner(innerKind, channel byte, sessionID, msgID uint32, payload []byte, fragStep int) ([][]byte, error) {
	if len(payload) > MaxICV6Datagram {
		return nil, ErrPayloadTooLarge
	}
	if fragStep == 0 {
		fragStep = DefaultFragPayload
	}
	if fragStep < 128 || fragStep > CVLRMaxPayload-InnerHdrLen {
		return nil, fmt.Errorf("invalid fragStep %d", fragStep)
	}
	fragCount := (len(payload) + fragStep - 1) / fragStep
	if fragCount == 0 {
		fragCount = 1
	}
	if fragCount > MaxFragmentsPerMsg {
		return nil, fmt.Errorf("fragment count %d exceeds limit %d", fragCount, MaxFragmentsPerMsg)
	}
	out := make([][]byte, 0, fragCount)
	for i := 0; i < fragCount; i++ {
		start := i * fragStep
		end := start + fragStep
		if end > len(payload) {
			end = len(payload)
		}
		f := make([]byte, InnerHdrLen+end-start)
		f[0], f[1] = InnerMagic0, InnerMagic1
		f[2] = InnerVersion
		f[3] = innerKind
		f[4] = channel
		binary.BigEndian.PutUint16(f[6:8], uint16(i))
		binary.BigEndian.PutUint16(f[8:10], uint16(fragCount))
		binary.BigEndian.PutUint32(f[10:14], msgID)
		binary.BigEndian.PutUint32(f[14:18], uint32(len(payload)))
		binary.BigEndian.PutUint32(f[18:22], sessionID)
		binary.BigEndian.PutUint16(f[22:24], uint16(fragStep))
		copy(f[InnerHdrLen:], payload[start:end])
		if len(f) > CVLRMaxPayload {
			return nil, errors.New("internal error: fragment exceeds CVLR payload budget")
		}
		out = append(out, f)
	}
	return out, nil
}

type innerHeader struct {
	kind     byte
	channel  byte
	fragIdx  uint16
	fragCnt  uint16
	msgID    uint32
	totalLen int
	session  uint32
	fragStep int
	payload  []byte
}

func parseInnerFrame(frame []byte) (innerHeader, error) {
	if len(frame) < InnerHdrLen || frame[0] != InnerMagic0 || frame[1] != InnerMagic1 || frame[2] != InnerVersion {
		return innerHeader{}, ErrBadInnerFrame
	}
	if frame[5] != 0 {
		return innerHeader{}, ErrBadInnerFrame
	}
	fragCnt := int(binary.BigEndian.Uint16(frame[8:10]))
	fragIdx := int(binary.BigEndian.Uint16(frame[6:8]))
	totalLen := int(binary.BigEndian.Uint32(frame[14:18]))
	fragStep := int(binary.BigEndian.Uint16(frame[22:24]))
	h := innerHeader{
		kind:     frame[3],
		channel:  frame[4],
		fragIdx:  uint16(fragIdx),
		fragCnt:  uint16(fragCnt),
		msgID:    binary.BigEndian.Uint32(frame[10:14]),
		totalLen: totalLen,
		session:  binary.BigEndian.Uint32(frame[18:22]),
		fragStep: fragStep,
		payload:  frame[InnerHdrLen:],
	}
	if h.kind != InnerKindData && h.kind != InnerKindSignal {
		return innerHeader{}, ErrBadInnerFrame
	}
	if h.channel > byte(ClientDiscPortCount) {
		return innerHeader{}, ErrBadInnerFrame
	}
	if fragCnt < 1 || fragCnt > MaxFragmentsPerMsg || fragIdx >= fragCnt {
		return innerHeader{}, ErrBadInnerFrame
	}
	if totalLen < 0 || totalLen > MaxICV6Datagram {
		return innerHeader{}, ErrPayloadTooLarge
	}
	if fragStep < 1 || fragStep > CVLRMaxPayload-InnerHdrLen {
		return innerHeader{}, ErrBadInnerFrame
	}
	// Verify non-final fragment count fits and every expected length matches exactly.
	minTotal := fragStep * (fragCnt - 1)
	if totalLen < minTotal || totalLen > minTotal+fragStep {
		return innerHeader{}, ErrBadInnerFrame
	}
	want := fragStep
	if fragIdx == fragCnt-1 {
		want = totalLen - minTotal
	}
	if len(h.payload) != want || len(frame) > CVLRMaxPayload {
		return innerHeader{}, ErrBadInnerFrame
	}
	return h, nil
}

// ValidateInnerFragment validates an inner frame without retaining its payload.
func ValidateInnerFragment(frame []byte) error {
	_, err := parseInnerFrame(frame)
	return err
}

type reasmKey struct {
	peer    uint32
	session uint32
	msgID   uint32
}

type reasmEntry struct {
	kind     byte
	channel  byte
	fragCnt  uint16
	fragStep int
	totalLen int
	parts    [][]byte
	got      int
	deadline time.Time
	created  time.Time
}

// ReassemblyResult is returned by Add/AddAt. Payload is only non-nil when Ready
// is true; partial datagrams are never returned.
type ReassemblyResult struct {
	Ready     bool
	InnerKind byte
	Channel   byte
	Payload   []byte
}

// Reassembler is safe for concurrent use and bounds both memory and time.
type Reassembler struct {
	mu      sync.Mutex
	timeout time.Duration
	maxPend int
	maxPeer int
	pending map[reasmKey]*reasmEntry
	evicted int
	expired int
}

func NewReassembler(timeout time.Duration) *Reassembler {
	return NewReassemblerWithPeerLimit(timeout, 0)
}

// NewReassemblerWithPeerLimit also limits simultaneous assemblies per source.
func NewReassemblerWithPeerLimit(timeout time.Duration, perPeer int) *Reassembler {
	if timeout <= 0 {
		timeout = 3 * time.Second
	}
	return &Reassembler{
		timeout: timeout,
		maxPend: MaxPendingMessages,
		maxPeer: perPeer,
		pending: make(map[reasmKey]*reasmEntry),
	}
}

func (r *Reassembler) Add(peerID uint32, frame []byte) (ReassemblyResult, error) {
	return r.AddAt(time.Now(), peerID, frame)
}

func (r *Reassembler) AddAt(now time.Time, peerID uint32, frame []byte) (ReassemblyResult, error) {
	h, err := parseInnerFrame(frame)
	if err != nil {
		return ReassemblyResult{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	r.evictLocked(now)
	if r.pending == nil {
		r.pending = make(map[reasmKey]*reasmEntry)
	}
	key := reasmKey{peer: peerID, session: h.session, msgID: h.msgID}
	e, ok := r.pending[key]
	if ok {
		if e.fragCnt != h.fragCnt || e.fragStep != h.fragStep || e.totalLen != h.totalLen || e.kind != h.kind || e.channel != h.channel {
			delete(r.pending, key)
			return ReassemblyResult{}, ErrFragmentMismatch
		}
	} else {
		if r.maxPeer > 0 {
			count := 0
			for key := range r.pending {
				if key.peer == peerID {
					count++
				}
			}
			if count >= r.maxPeer {
				return ReassemblyResult{}, ErrReassemblyPeerLimit
			}
		}
		if len(r.pending) >= r.maxPend {
			// Drop the oldest pending entry rather than growing without bound.
			var oldestKey reasmKey
			var oldest time.Time
			first := true
			for k, v := range r.pending {
				if first || v.created.Before(oldest) {
					oldest = v.created
					oldestKey = k
					first = false
				}
			}
			delete(r.pending, oldestKey)
			r.evicted++
		}
		e = &reasmEntry{
			kind: h.kind, channel: h.channel, fragCnt: h.fragCnt, fragStep: h.fragStep,
			totalLen: h.totalLen, parts: make([][]byte, h.fragCnt), deadline: now.Add(r.timeout), created: now,
		}
		r.pending[key] = e
	}
	idx := int(h.fragIdx)
	if e.parts[idx] != nil {
		if !bytes.Equal(e.parts[idx], h.payload) {
			delete(r.pending, key)
			return ReassemblyResult{}, ErrFragmentConflict
		}
		return ReassemblyResult{}, nil // duplicate fragment: idempotent no-op
	}
	e.parts[idx] = append([]byte(nil), h.payload...)
	e.got++
	e.deadline = now.Add(r.timeout)
	if e.got < int(e.fragCnt) {
		return ReassemblyResult{}, nil
	}
	full := make([]byte, 0, e.totalLen)
	for _, part := range e.parts {
		full = append(full, part...)
	}
	delete(r.pending, key)
	if len(full) != e.totalLen {
		return ReassemblyResult{}, ErrFragmentMismatch
	}
	return ReassemblyResult{Ready: true, InnerKind: e.kind, Channel: e.channel, Payload: full}, nil
}

func (r *Reassembler) evictLocked(now time.Time) {
	for k, e := range r.pending {
		if now.After(e.deadline) {
			delete(r.pending, k)
			r.expired++
		}
	}
}

// ExpiredTotal returns the cumulative number of assemblies expired by timeout.
func (r *Reassembler) ExpiredTotal() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.expired
}

// SweepExpired removes timed-out incomplete assemblies and returns how many
// messages were discarded (their partial payloads are never delivered).
func (r *Reassembler) SweepExpired(now time.Time) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for k, e := range r.pending {
		if now.After(e.deadline) {
			delete(r.pending, k)
			n++
		}
	}
	r.expired += n
	return n
}

func (r *Reassembler) Pending() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.pending)
}

// DropPeer removes all partial frames for a source whose association changed.
func (r *Reassembler) DropPeer(peerID uint32) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for key := range r.pending {
		if key.peer == peerID {
			delete(r.pending, key)
		}
	}
}
