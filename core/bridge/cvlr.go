package bridge

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// CVLR v1 wire protocol (CivLink-work civlink/agent/src/cvlr.rs and
// civlink/relay/src/main.rs). Unlike cvlr.rs::encode, EncodeCVLR never truncates
// oversized payloads: it returns ErrCVLROversize instead.
const (
	CVLRMagic            = "CVLR"
	CVLRVersion     byte = 1
	CVLRHeaderLen        = 24
	CVLRMaxDatagram      = 1400
	CVLRMaxPayload       = CVLRMaxDatagram - CVLRHeaderLen // 1376

	CVLRKindRegister     byte = 1
	CVLRKindRegisterOK   byte = 2
	CVLRKindData         byte = 3
	CVLRKindHeartbeat    byte = 4
	CVLRKindHeartbeatAck byte = 5
	CVLRKindError        byte = 6

	CVLRErrBadRoom   byte = 1
	CVLRErrBadToken  byte = 2
	CVLRErrUnregAddr byte = 3
	CVLRErrNoPeer    byte = 4
)

var ErrCVLROversize = errors.New("CVLR payload exceeds 1376-byte wire limit (refusing to truncate)")

type CVLRPacket struct {
	Kind    byte
	Room    uint32
	Src     uint32
	Dst     uint32
	Seq     uint32
	Payload []byte
}

// EncodeCVLR encodes a CVLR frame. Payloads above CVLRMaxPayload are rejected,
// never silently sliced.
func EncodeCVLR(kind byte, room, src, dst, seq uint32, payload []byte) ([]byte, error) {
	if len(payload) > CVLRMaxPayload {
		return nil, ErrCVLROversize
	}
	out := make([]byte, CVLRHeaderLen+len(payload))
	copy(out[0:4], CVLRMagic)
	out[4] = CVLRVersion
	out[5] = kind
	binary.BigEndian.PutUint32(out[6:10], room)
	binary.BigEndian.PutUint32(out[10:14], src)
	binary.BigEndian.PutUint32(out[14:18], dst)
	binary.BigEndian.PutUint32(out[18:22], seq)
	binary.BigEndian.PutUint16(out[22:24], uint16(len(payload)))
	copy(out[CVLRHeaderLen:], payload)
	return out, nil
}

func DecodeCVLR(buf []byte) (CVLRPacket, error) {
	if len(buf) < CVLRHeaderLen {
		return CVLRPacket{}, errors.New("CVLR frame shorter than header")
	}
	if string(buf[0:4]) != CVLRMagic {
		return CVLRPacket{}, errors.New("CVLR bad magic")
	}
	if buf[4] != CVLRVersion {
		return CVLRPacket{}, fmt.Errorf("CVLR unsupported version %d", buf[4])
	}
	plen := int(binary.BigEndian.Uint16(buf[22:24]))
	if plen > CVLRMaxPayload {
		return CVLRPacket{}, ErrCVLROversize
	}
	if len(buf) != CVLRHeaderLen+plen {
		return CVLRPacket{}, errors.New("CVLR declared payload length mismatch")
	}
	p := CVLRPacket{
		Kind: buf[5],
		Room: binary.BigEndian.Uint32(buf[6:10]),
		Src:  binary.BigEndian.Uint32(buf[10:14]),
		Dst:  binary.BigEndian.Uint32(buf[14:18]),
		Seq:  binary.BigEndian.Uint32(buf[18:22]),
	}
	p.Payload = append([]byte(nil), buf[CVLRHeaderLen:]...)
	return p, nil
}

// CVLRIncoming applies the same local-acceptance filter as cvlr.rs::incoming.
func CVLRIncoming(buf []byte, room, peer uint32) (CVLRPacket, bool) {
	p, err := DecodeCVLR(buf)
	if err != nil || p.Room != room {
		return CVLRPacket{}, false
	}
	switch p.Kind {
	case CVLRKindData:
		return p, p.Dst == peer && p.Src != 0 && p.Src != peer
	case CVLRKindRegisterOK, CVLRKindHeartbeatAck:
		return p, p.Src == peer && p.Dst == 0 && len(p.Payload) == 0
	case CVLRKindError:
		return p, p.Src == peer && p.Dst == 0 && len(p.Payload) == 1
	}
	return CVLRPacket{}, false
}

func randomPeerID(room uint32) uint32 {
	var b [4]byte
	_, _ = rand.Read(b[:])
	id := binary.BigEndian.Uint32(b[:])
	if id == 0 || id == DefaultHostPeerID || id == room {
		id = 0x40000000 | (id & 0x0FFFFFFF)
	}
	return id
}

// LocalRelayServer is a zero-dependency CVLR relay for loopback tests and
// self-hosted Bridge relays. It mirrors civlink/relay/src/main.rs semantics:
// REGISTER (8-byte token), unicast DATA to dst, broadcast DATA with dst=0 fanned
// out to other peers in the room (rewritten dst, no echo to sender), HEARTBEAT,
// and 45s idle reaping.
type LocalRelayServer struct {
	conn      *net.UDPConn
	token     uint64
	mu        sync.Mutex
	peers     map[relayKey]*relayPeer
	closed    chan struct{}
	closeOnce sync.Once
	wg        sync.WaitGroup

	forwarded  uint64
	dropped    uint64
	registered uint64
}

type relayKey struct {
	room uint32
	peer uint32
}

type relayPeer struct {
	addr     *net.UDPAddr
	lastSeen time.Time
}

// StartLocalRelay binds a CVLR relay on the given UDP bind address (pass
// "127.0.0.1:0" for an ephemeral loopback port; port 34800 for a real local relay).
func StartLocalRelay(bindAddr string, token uint64) (*LocalRelayServer, error) {
	addr, err := net.ResolveUDPAddr("udp", bindAddr)
	if err != nil {
		return nil, err
	}
	c, err := net.ListenUDP("udp", addr)
	if err != nil {
		return nil, err
	}
	_ = c.SetReadBuffer(4 << 20)
	_ = c.SetWriteBuffer(2 << 20)
	s := &LocalRelayServer{
		conn:   c,
		token:  token,
		peers:  make(map[relayKey]*relayPeer),
		closed: make(chan struct{}),
	}
	s.wg.Add(1)
	go s.loop()
	return s, nil
}

func (s *LocalRelayServer) LocalAddr() *net.UDPAddr {
	return s.conn.LocalAddr().(*net.UDPAddr)
}

func (s *LocalRelayServer) Close() {
	s.closeOnce.Do(func() {
		close(s.closed)
		_ = s.conn.Close()
		s.wg.Wait()
	})
}

func (s *LocalRelayServer) loop() {
	defer s.wg.Done()
	buf := make([]byte, 65536)
	lastReap := time.Now()
	for {
		_ = s.conn.SetReadDeadline(time.Now().Add(250 * time.Millisecond))
		n, from, err := s.conn.ReadFromUDP(buf)
		if err != nil {
			select {
			case <-s.closed:
				return
			default:
			}
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				if time.Since(lastReap) > 5*time.Second {
					lastReap = time.Now()
					s.reap()
				}
				continue
			}
			return
		}
		out := s.handle(buf[:n], from)
		for _, m := range out {
			_, _ = s.conn.WriteToUDP(m.data, m.to)
		}
	}
}

type relayOut struct {
	to   *net.UDPAddr
	data []byte
}

func (s *LocalRelayServer) handle(datagram []byte, from *net.UDPAddr) []relayOut {
	p, err := DecodeCVLR(datagram)
	if err != nil {
		atomic.AddUint64(&s.dropped, 1)
		return nil
	}
	now := time.Now()
	errFrame := func(code byte) []relayOut {
		b, _ := EncodeCVLR(CVLRKindError, p.Room, p.Src, 0, p.Seq, []byte{code})
		return []relayOut{{to: from, data: b}}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	switch p.Kind {
	case CVLRKindRegister:
		if p.Room == 0 || p.Src == 0 || len(p.Payload) != 8 {
			atomic.AddUint64(&s.dropped, 1)
			return errFrame(CVLRErrBadRoom)
		}
		tok := binary.BigEndian.Uint64(p.Payload)
		if s.token != 0 && tok != s.token {
			atomic.AddUint64(&s.dropped, 1)
			return errFrame(CVLRErrBadToken)
		}
		addrCopy := *from
		s.peers[relayKey{p.Room, p.Src}] = &relayPeer{addr: &addrCopy, lastSeen: now}
		atomic.AddUint64(&s.registered, 1)
		b, _ := EncodeCVLR(CVLRKindRegisterOK, p.Room, p.Src, 0, p.Seq, nil)
		return []relayOut{{to: from, data: b}}

	case CVLRKindData, CVLRKindHeartbeat:
		key := relayKey{p.Room, p.Src}
		sp, ok := s.peers[key]
		if !ok || sp.addr.String() != from.String() || now.Sub(sp.lastSeen) >= 45*time.Second {
			atomic.AddUint64(&s.dropped, 1)
			return errFrame(CVLRErrUnregAddr)
		}
		sp.lastSeen = now
		if p.Kind == CVLRKindHeartbeat {
			b, _ := EncodeCVLR(CVLRKindHeartbeatAck, p.Room, p.Src, 0, p.Seq, nil)
			return []relayOut{{to: from, data: b}}
		}
		var out []relayOut
		if p.Dst == 0 {
			for k, rp := range s.peers {
				if k.room != p.Room || k.peer == p.Src || now.Sub(rp.lastSeen) >= 45*time.Second {
					continue
				}
				if rp.addr.String() == from.String() {
					continue
				}
				b, encErr := EncodeCVLR(CVLRKindData, p.Room, p.Src, k.peer, p.Seq, p.Payload)
				if encErr == nil {
					out = append(out, relayOut{to: rp.addr, data: b})
				}
			}
		} else {
			rp, ok := s.peers[relayKey{p.Room, p.Dst}]
			if !ok || now.Sub(rp.lastSeen) >= 45*time.Second {
				atomic.AddUint64(&s.dropped, 1)
				return errFrame(CVLRErrNoPeer)
			}
			if rp.addr.String() != from.String() {
				b, encErr := EncodeCVLR(CVLRKindData, p.Room, p.Src, p.Dst, p.Seq, p.Payload)
				if encErr == nil {
					out = append(out, relayOut{to: rp.addr, data: b})
				}
			}
		}
		atomic.AddUint64(&s.forwarded, uint64(len(out)))
		return out
	}
	atomic.AddUint64(&s.dropped, 1)
	return nil
}

func (s *LocalRelayServer) reap() {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for k, p := range s.peers {
		if now.Sub(p.lastSeen) >= 45*time.Second {
			delete(s.peers, k)
		}
	}
}

func (s *LocalRelayServer) Stats() (forwarded, dropped, registered uint64) {
	return atomic.LoadUint64(&s.forwarded), atomic.LoadUint64(&s.dropped), atomic.LoadUint64(&s.registered)
}
