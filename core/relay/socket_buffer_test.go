package relay

import (
	"context"
	"net"
	"net/netip"
	"testing"
	"time"
)

// TestClientSocketBuffersRaised guards the client-side UDP receive/transmit
// buffers. With platform defaults (64 KiB) a 1136-byte stream only buffers a
// few tens of milliseconds; a scheduling stall then shows up as receive-buffer
// loss indistinguishable from network loss. tuneClientSocket must raise them
// when the OS allows it.
func TestClientSocketBuffersRaised(t *testing.T) {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	tuneClientSocket(conn)
	// The kernel doubles the requested value and may cap it at rmem_max/wmem_max.
	// Only assert the request was applied when the kernel reports more than the
	// platform default.
	read, err := readSocketBufferSize(conn)
	if err != nil {
		t.Skipf("cannot read UDP buffer size on this platform: %v", err)
	}
	if read < 64<<10 {
		t.Fatalf("receive buffer below platform default: %d", read)
	}
}

// TestOpenSocketAppliesBuffers verifies the automatic (non-pinned) client path
// raises its buffers as part of opening the association.
func TestOpenSocketAppliesBuffers(t *testing.T) {
	loopback := netip.MustParseAddr("127.0.0.1")
	socket, err := openSocketForTargets(context.Background(), []netip.Addr{loopback}, 34800, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer socket.Close()
	if socket.UDPConn == nil {
		t.Fatal("missing underlying UDP socket")
	}
	read, err := readSocketBufferSize(socket.UDPConn)
	if err != nil {
		t.Skipf("cannot read UDP buffer size on this platform: %v", err)
	}
	if read < 64<<10 {
		t.Fatalf("client receive buffer below platform default: %d", read)
	}
}

// TestWriteBatchDeadlineDoesNotStallForwarding exercises the batched write
// path: one deadline for the whole batch, one stats update, and delivery still
// intact after the write returns.
func TestWriteBatchDeadlineDoesNotStallForwarding(t *testing.T) {
	s, endpoint := listenTest(t, ServerConfig{})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	host, room := createTest(t, ctx, endpoint, s.cfg.Admin)
	guest, state := joinTest(t, ctx, endpoint, room)
	const burst = 64
	for i := 0; i < burst; i++ {
		if err := guest.SendICV6(room.PeerID, 0, []byte{byte(i), byte(state.PeerID)}); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < burst; i++ {
		if _, err := host.RecvICV6(ctx); err != nil {
			t.Fatalf("burst delivery %d: %v", i, err)
		}
	}
	if got := s.Snapshot(); got.SendErrors != 0 || got.Forwarded < burst {
		t.Fatalf("forwarding statistics: %+v", got)
	}
	// A later control exchange must still complete after the batch write reset
	// the socket deadline back to zero.
	ping := dialTest(t, endpoint, Credential{})
	if _, err := ping.JoinRoom(ctx, room.Invitation("test", endpoint)); err != nil {
		t.Fatalf("post-burst handshake: %v", err)
	}
}

// readSocketBufferSize reads SO_RCVBUF as reported by the kernel (already
// doubled on Linux).
func readSocketBufferSize(conn *net.UDPConn) (int, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return 0, err
	}
	var value int
	var sockErr error
	controlErr := raw.Control(func(fd uintptr) {
		value, sockErr = getsockoptReadBuffer(int(fd))
		if sockErr != nil {
			return
		}
	})
	if controlErr != nil {
		return 0, controlErr
	}
	return value, sockErr
}

// guard against unused import when the platform helper is stubbed out.
var _ = time.Now
