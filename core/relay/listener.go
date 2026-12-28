package relay

import (
	"errors"
	"net"
	"time"
)

// DefaultBind is the cloud relay's default UDP listener address.
const DefaultBind = "0.0.0.0:34800"

// Listener serves CVL2 datagrams on a UDP socket.
type Listener struct {
	conn *net.UDPConn
	done chan struct{}
	err  error
}

// Listen starts a UDP listener for this server. The caller must close it.
func (s *Server) Listen(bind string) (*Listener, error) {
	addr, err := net.ResolveUDPAddr("udp", bind)
	if err != nil {
		return nil, err
	}
	network := "udp"
	if addr.IP.To4() != nil {
		network = "udp4"
	} else if addr.IP != nil {
		network = "udp6"
	}
	conn, err := net.ListenUDP(network, addr)
	if err != nil {
		return nil, err
	}
	_ = conn.SetReadBuffer(4 << 20)
	_ = conn.SetWriteBuffer(2 << 20)
	l := &Listener{conn: conn, done: make(chan struct{})}
	go l.run(s)
	return l, nil
}

func (l *Listener) LocalAddr() net.Addr { return l.conn.LocalAddr() }

func (l *Listener) Close() {
	_ = l.conn.Close()
	<-l.done
}

func (l *Listener) Done() <-chan struct{} { return l.done }

// Err waits for the listener to stop and returns any terminal read error.
func (l *Listener) Err() error {
	<-l.done
	return l.err
}

func (l *Listener) run(s *Server) {
	defer close(l.done)
	defer l.conn.Close()
	// Read the full UDP datagram so oversized packets cannot be accepted
	// based on a valid prefix.
	buf := make([]byte, 65536)
	const tickInterval = 5 * time.Second
	nextTick := time.Now().Add(tickInterval)
	for {
		_ = l.conn.SetReadDeadline(nextTick)
		n, from, err := l.conn.ReadFromUDP(buf)
		now := time.Now()
		if !now.Before(nextTick) {
			s.tickUDP(l.conn, now)
			nextTick = now.Add(tickInterval)
		}
		if err == nil {
			s.handleUDP(l.conn, buf[:n], from, now)
			continue
		}
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if ne, ok := err.(net.Error); ok && ne.Timeout() {
			continue
		}
		l.err = err
		return
	}
}
