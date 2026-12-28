package bridge

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"net"
	"sync"
	"sync/atomic"
)

// Minimal RFC 5389 STUN Binding client and server (stdlib only), mirroring the
// candidate-discovery role of CivLink-work agent/src/stun.rs but reusable on an
// existing Bridge WAN socket so NAT pinholes match the data socket.

const (
	STUNMagicCookie     uint32 = 0x2112A442
	stunTypeBindingReq  uint16 = 0x0001
	stunTypeBindingResp uint16 = 0x0101
	stunAttrMappedAddr  uint16 = 0x0001
	stunAttrXORMapped   uint16 = 0x0020
)

func newSTUNRequest(txn *[12]byte) []byte {
	var raw [12]byte
	_, _ = rand.Read(raw[:])
	copy(txn[:], raw[:])
	out := make([]byte, 20)
	binary.BigEndian.PutUint16(out[0:2], stunTypeBindingReq)
	binary.BigEndian.PutUint16(out[2:4], 0)
	binary.BigEndian.PutUint32(out[4:8], STUNMagicCookie)
	copy(out[8:20], txn[:])
	return out
}

func isSTUNMessage(buf []byte) bool {
	return len(buf) >= 20 && buf[4] == 0x21 && buf[5] == 0x12 && buf[6] == 0xA4 && buf[7] == 0x42
}

func buildSTUNSuccess(txn []byte, mapped *net.UDPAddr) []byte {
	var addrBytes []byte
	fam := byte(0x01)
	if mapped.IP.To4() != nil {
		addrBytes = mapped.IP.To4()
	} else {
		fam = 0x02
		addrBytes = mapped.IP.To16()
	}
	// Attribute value = 1B reserved + 1B family + 2B port + address; STUN TLV adds 4B header.
	attrValLen := 4 + len(addrBytes)
	attrLen := 4 + attrValLen
	out := make([]byte, 20+attrLen)
	binary.BigEndian.PutUint16(out[0:2], stunTypeBindingResp)
	binary.BigEndian.PutUint16(out[2:4], uint16(attrLen))
	binary.BigEndian.PutUint32(out[4:8], STUNMagicCookie)
	copy(out[8:20], txn)
	off := 20
	binary.BigEndian.PutUint16(out[off:off+2], stunAttrXORMapped)
	binary.BigEndian.PutUint16(out[off+2:off+4], uint16(attrValLen))
	out[off+5] = fam
	xport := uint16(mapped.Port) ^ uint16(STUNMagicCookie>>16)
	binary.BigEndian.PutUint16(out[off+6:off+8], xport)
	if fam == 0x01 {
		for i := 0; i < 4; i++ {
			out[off+8+i] = addrBytes[i] ^ byte(STUNMagicCookie>>(24-8*i))
		}
	} else {
		cookie := []byte{0x21, 0x12, 0xA4, 0x42}
		for i := 0; i < 16; i++ {
			m := cookie[i%4]
			if i >= 4 {
				m = txn[i-4]
			}
			out[off+8+i] = addrBytes[i] ^ m
		}
	}
	return out
}

func parseSTUNResponse(buf []byte, wantTxn [12]byte) (*net.UDPAddr, error) {
	if !isSTUNMessage(buf) || binary.BigEndian.Uint16(buf[0:2]) != stunTypeBindingResp {
		return nil, errors.New("not a STUN binding response")
	}
	if string(buf[8:20]) != string(wantTxn[:]) {
		return nil, errors.New("STUN transaction ID mismatch")
	}
	attrLen := int(binary.BigEndian.Uint16(buf[2:4]))
	if 20+attrLen > len(buf) || attrLen%4 != 0 {
		return nil, errors.New("STUN invalid attribute length")
	}
	end := 20 + attrLen
	var fallback *net.UDPAddr
	for i := 20; i+4 <= end; {
		atype := binary.BigEndian.Uint16(buf[i : i+2])
		alen := int(binary.BigEndian.Uint16(buf[i+2 : i+4]))
		aval := i + 4
		if aval+alen > end {
			return nil, errors.New("STUN attribute overrun")
		}
		if alen >= 8 && (atype == stunAttrXORMapped || atype == stunAttrMappedAddr) {
			fam := buf[aval+1]
			port := binary.BigEndian.Uint16(buf[aval+2 : aval+4])
			if atype == stunAttrXORMapped {
				port ^= uint16(STUNMagicCookie >> 16)
			}
			if fam == 0x01 && alen >= 8 {
				ip := make(net.IP, 4)
				if atype == stunAttrXORMapped {
					for k := 0; k < 4; k++ {
						ip[k] = buf[aval+4+k] ^ byte(STUNMagicCookie>>(24-8*k))
					}
				} else {
					copy(ip, buf[aval+4:aval+8])
				}
				addr := &net.UDPAddr{IP: ip, Port: int(port)}
				if atype == stunAttrXORMapped {
					return addr, nil
				}
				fallback = addr
			} else if fam == 0x02 && alen >= 20 {
				raw := buf[aval+4 : aval+20]
				ip := make(net.IP, 16)
				if atype == stunAttrXORMapped {
					cookie := []byte{0x21, 0x12, 0xA4, 0x42}
					for k := 0; k < 16; k++ {
						m := cookie[k%4]
						if k >= 4 {
							m = wantTxn[k-4]
						}
						ip[k] = raw[k] ^ m
					}
				} else {
					copy(ip, raw)
				}
				addr := &net.UDPAddr{IP: ip, Port: int(port)}
				if atype == stunAttrXORMapped {
					return addr, nil
				}
				fallback = addr
			}
		}
		i = aval + ((alen + 3) &^ 3)
	}
	if fallback != nil {
		return fallback, nil
	}
	return nil, errors.New("STUN response missing mapped address")
}

// STUNServer responds to RFC 5389 Binding requests on the bound UDP socket.
type STUNServer struct {
	conn      *net.UDPConn
	done      chan struct{}
	closeOnce sync.Once
	readErr   error
	replies   atomic.Uint64
}

// LocalSTUNServer is the legacy name of STUNServer.
type LocalSTUNServer = STUNServer

func StartLocalSTUN(bindAddr string) (*LocalSTUNServer, error) {
	return StartSTUN(bindAddr)
}

func StartSTUN(bindAddr string) (*STUNServer, error) {
	c, err := listenServerUDP(bindAddr)
	if err != nil {
		return nil, err
	}
	s := &STUNServer{conn: c, done: make(chan struct{})}
	go s.loop()
	return s, nil
}

func (s *STUNServer) loop() {
	defer close(s.done)
	buf := make([]byte, 65536)
	for {
		n, from, err := s.conn.ReadFromUDP(buf)
		if err != nil {
			if !errors.Is(err, net.ErrClosed) {
				s.readErr = err
			}
			return
		}
		b := buf[:n]
		if !validSTUNBindingRequest(b) {
			continue
		}
		resp := buildSTUNSuccess(b[8:20], from)
		if _, err := s.conn.WriteToUDP(resp, from); err == nil {
			s.replies.Add(1)
		}
	}
}

func validSTUNBindingRequest(b []byte) bool {
	if !isSTUNMessage(b) || binary.BigEndian.Uint16(b[0:2]) != stunTypeBindingReq {
		return false
	}
	length := int(binary.BigEndian.Uint16(b[2:4]))
	if length%4 != 0 || length != len(b)-20 {
		return false
	}
	for offset := 20; offset < len(b); {
		size := int(binary.BigEndian.Uint16(b[offset+2 : offset+4]))
		offset += 4 + ((size + 3) &^ 3)
		if offset > len(b) {
			return false
		}
	}
	return true
}

func (s *STUNServer) Addr() *net.UDPAddr    { return s.conn.LocalAddr().(*net.UDPAddr) }
func (s *STUNServer) Done() <-chan struct{} { return s.done }
func (s *STUNServer) Replies() uint64       { return s.replies.Load() }

// Err returns a listener error after Done is closed.
func (s *STUNServer) Err() error {
	<-s.done
	return s.readErr
}

func (s *STUNServer) Close() {
	s.closeOnce.Do(func() {
		_ = s.conn.Close()
		<-s.done
	})
}
