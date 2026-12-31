//go:build windows

package relay

import (
	"context"
	"encoding/binary"
	"errors"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// pipeClient is a minimal ICRL client used by the integration tests. It connects
// to the server pipe and can send/recv frames. It uses synchronous ReadFile/
// WriteFile on a byte-mode pipe.
type pipeClient struct {
	h windows.Handle
}

func dialPipe(t *testing.T, name string) *pipeClient {
	t.Helper()
	path, _ := windows.UTF16PtrFromString(`\\.\pipe\` + name)
	deadline := time.Now().Add(3 * time.Second)
	for {
		h, err := windows.CreateFile(path, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING, 0, 0)
		if err == nil {
			return &pipeClient{h: h}
		}
		if time.Now().After(deadline) {
			t.Fatalf("dial pipe %q: %v", name, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (c *pipeClient) close() { windows.CloseHandle(c.h) }

func (c *pipeClient) send(t *testing.T, f ICRLFrame) {
	t.Helper()
	raw, err := EncodeICRL(f)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	var n uint32
	if err := windows.WriteFile(c.h, raw, &n, nil); err != nil {
		t.Fatalf("write: %v", err)
	}
}

func (c *pipeClient) recv(t *testing.T) ICRLFrame {
	t.Helper()
	hdr := make([]byte, ICRLHeaderSize)
	readFull(t, c.h, hdr)
	f, err := DecodeICRLHeader(hdr)
	if err != nil {
		t.Fatalf("decode header: %v", err)
	}
	if len(f.Payload) > 0 {
		readFull(t, c.h, f.Payload)
	}
	return f
}

func readFull(t *testing.T, h windows.Handle, buf []byte) {
	t.Helper()
	off := 0
	for off < len(buf) {
		var n uint32
		if err := windows.ReadFile(h, buf[off:], &n, nil); err != nil {
			t.Fatalf("read: %v", err)
		}
		if n == 0 {
			t.Fatal("pipe closed mid-frame")
		}
		off += int(n)
	}
}

// openTestTransport opens a transport for the current process PID (so the pipe
// client, which is this process, matches). It returns the transport and params.
func openTestTransport(t *testing.T, gen uint64) *LocalTransport {
	t.Helper()
	params, err := NewSessionParams(gen, uint32(os.Getpid()))
	if err != nil {
		t.Fatal(err)
	}
	tr, err := OpenLocalTransport(LocalTransportConfig{GamePID: uint32(os.Getpid()), Params: params, QueueFrames: 8})
	if err != nil {
		t.Fatalf("open transport: %v", err)
	}
	t.Cleanup(func() { tr.Close() })
	return tr
}

func TestLocalTransportHandshakeAndData(t *testing.T) {
	tr := openTestTransport(t, 3)
	params := tr.Params()
	client := dialPipe(t, params.Pipe)
	defer client.close()

	// Send Hello with the correct nonce/generation.
	client.send(t, ICRLFrame{Kind: ICRLHello, Generation: params.Generation, Payload: params.Nonce[:]})

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := tr.WaitReady(ctx); err != nil {
		t.Fatalf("wait ready: %v", err)
	}

	// Server sends Ready; client should receive it.
	ready := ICRLFrame{Kind: ICRLReady, Generation: params.Generation}
	ready.Payload = make([]byte, 8)
	binary.BigEndian.PutUint32(ready.Payload[0:4], 2)
	binary.BigEndian.PutUint32(ready.Payload[4:8], 1)
	if err := tr.Send(ready); err != nil {
		t.Fatal(err)
	}
	got := client.recv(t)
	if got.Kind != ICRLReady || binary.BigEndian.Uint32(got.Payload[0:4]) != 2 || binary.BigEndian.Uint32(got.Payload[4:8]) != 1 {
		t.Fatalf("ready: %+v", got)
	}

	// Client sends a Data frame; server should receive it.
	payload := []byte{0xDE, 0xAD, 0xBE, 0xEF}
	client.send(t, ICRLFrame{Kind: ICRLData, Channel: 1, Generation: params.Generation, Peer: 1, Payload: payload})
	rctx, rcancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer rcancel()
	f, err := tr.Recv(rctx)
	if err != nil {
		t.Fatalf("recv data: %v", err)
	}
	if f.Kind != ICRLData || f.Channel != 1 || f.Peer != 1 || string(f.Payload) != string(payload) {
		t.Fatalf("data frame: %+v", f)
	}

	// Server sends Data; client should receive it.
	out := ICRLFrame{Kind: ICRLData, Channel: 0, Generation: params.Generation, Peer: 2, Payload: []byte{1, 2, 3}}
	if err := tr.Send(out); err != nil {
		t.Fatal(err)
	}
	got = client.recv(t)
	if got.Kind != ICRLData || got.Peer != 2 || string(got.Payload) != string(out.Payload) {
		t.Fatalf("outbound data: %+v", got)
	}
}

func TestLocalTransportRejectsWrongNonce(t *testing.T) {
	tr := openTestTransport(t, 4)
	params := tr.Params()
	client := dialPipe(t, params.Pipe)
	defer client.close()

	bad := make([]byte, ICRLNonceSize)
	client.send(t, ICRLFrame{Kind: ICRLHello, Generation: params.Generation, Payload: bad})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := tr.WaitReady(ctx); err == nil {
		t.Fatal("handshake should fail on wrong nonce")
	}
	waitFor(t, func() bool { return tr.Stats().InvalidFrames >= 1 })
}

func TestLocalTransportRejectsWrongGeneration(t *testing.T) {
	tr := openTestTransport(t, 5)
	params := tr.Params()
	client := dialPipe(t, params.Pipe)
	defer client.close()

	client.send(t, ICRLFrame{Kind: ICRLHello, Generation: params.Generation + 1, Payload: params.Nonce[:]})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := tr.WaitReady(ctx); err == nil {
		t.Fatal("handshake should fail on generation mismatch")
	}
}

func TestLocalTransportRejectsWrongPID(t *testing.T) {
	// Point the transport at a different PID than this process; the client
	// (this process) must be rejected.
	params, err := NewSessionParams(6, uint32(os.Getpid()))
	if err != nil {
		t.Fatal(err)
	}
	tr, err := OpenLocalTransport(LocalTransportConfig{GamePID: uint32(os.Getpid()) + 1, Params: params})
	if err != nil {
		t.Fatalf("open transport: %v", err)
	}
	defer tr.Close()
	client := dialPipe(t, params.Pipe)
	defer client.close()
	client.send(t, ICRLFrame{Kind: ICRLHello, Generation: params.Generation, Payload: params.Nonce[:]})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := tr.WaitReady(ctx); err == nil {
		t.Fatal("handshake should fail on PID mismatch")
	}
}

func TestLocalTransportCloseUnblocks(t *testing.T) {
	tr := openTestTransport(t, 7)
	params := tr.Params()
	client := dialPipe(t, params.Pipe)
	defer client.close()
	client.send(t, ICRLFrame{Kind: ICRLHello, Generation: params.Generation, Payload: params.Nonce[:]})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := tr.WaitReady(ctx); err != nil {
		t.Fatalf("wait ready: %v", err)
	}
	// Close should return promptly and unblock Recv.
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = tr.Recv(context.Background())
	}()
	if err := tr.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Recv did not unblock on Close")
	}
}

func TestLocalTransportQueueOverflow(t *testing.T) {
	tr := openTestTransport(t, 8) // QueueFrames = 8
	params := tr.Params()
	client := dialPipe(t, params.Pipe)
	defer client.close()
	client.send(t, ICRLFrame{Kind: ICRLHello, Generation: params.Generation, Payload: params.Nonce[:]})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := tr.WaitReady(ctx); err != nil {
		t.Fatalf("wait ready: %v", err)
	}
	// Do not drain recvQ; flood Data frames. Some must be dropped.
	for i := 0; i < 64; i++ {
		client.send(t, ICRLFrame{Kind: ICRLData, Channel: 0, Generation: params.Generation, Peer: 1, Payload: []byte{byte(i)}})
	}
	waitFor(t, func() bool { return tr.Stats().DroppedFrames > 0 })
}

func TestLocalTransportRejectsBadFrame(t *testing.T) {
	tr := openTestTransport(t, 9)
	params := tr.Params()
	client := dialPipe(t, params.Pipe)
	defer client.close()
	client.send(t, ICRLFrame{Kind: ICRLHello, Generation: params.Generation, Payload: params.Nonce[:]})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := tr.WaitReady(ctx); err != nil {
		t.Fatalf("wait ready: %v", err)
	}
	// Send a frame with a bad magic; the server should count it invalid and
	// close the session.
	raw := make([]byte, ICRLHeaderSize+1)
	raw[0] = 'X'
	var n uint32
	_ = windows.WriteFile(client.h, raw, &n, nil)
	waitFor(t, func() bool { return tr.Stats().InvalidFrames >= 1 })
}

// closeWithin asserts that Close returns before deadline and returns a nil
// error. A hang here is the regression this file guards against: Close used to
// block forever inside CloseHandle while the accept thread sat in a
// synchronous ConnectNamedPipe.
func closeWithin(t *testing.T, tr *LocalTransport, deadline time.Duration) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- tr.Close() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("close: %v", err)
		}
	case <-time.After(deadline):
		buf := make([]byte, 1<<20)
		n := runtime.Stack(buf, true)
		t.Fatalf("Close did not return within %v; goroutines:\n%s", deadline, buf[:n])
	}
}

// TestLocalTransportCloseAfterConnect mirrors the ui/TestCloudConfigFromTransport
// pattern from the integration regression: open a transport, let a client
// connect (no Hello), and close immediately. Repeated because the original hang
// was intermittent. It also sends a few lifecycle-inspection calls in between,
// like the UI does.
func TestLocalTransportCloseAfterConnect(t *testing.T) {
	for i := 0; i < 50; i++ {
		params, err := NewSessionParams(uint64(i+200), uint32(os.Getpid()))
		if err != nil {
			t.Fatal(err)
		}
		tr, err := OpenLocalTransport(LocalTransportConfig{GamePID: uint32(os.Getpid()), Params: params})
		if err != nil {
			t.Fatalf("open transport: %v", err)
		}
		client := dialPipe(t, params.Pipe)
		_ = tr.Params()
		_ = tr.PipeName()
		_ = tr.Stats()
		closeWithin(t, tr, 2*time.Second)
		client.close()
	}
}

// TestLocalTransportCloseWithoutClient is the exact regression found by the
// integration pass: a freshly opened transport with no DLL client connected
// must close promptly instead of hanging in the accept wait.
func TestLocalTransportCloseWithoutClient(t *testing.T) {
	for i := 0; i < 25; i++ {
		params, err := NewSessionParams(uint64(i+10), uint32(os.Getpid()))
		if err != nil {
			t.Fatal(err)
		}
		tr, err := OpenLocalTransport(LocalTransportConfig{GamePID: uint32(os.Getpid()), Params: params})
		if err != nil {
			t.Fatalf("open transport: %v", err)
		}
		closeWithin(t, tr, 2*time.Second)
		if s := tr.Stats(); s.Connected {
			t.Fatalf("unexpected connected state: %+v", s)
		}
	}
}

// TestLocalTransportCloseImmediately closes the transport as soon as it is
// created, racing the accept goroutine's startup. It exercises the window
// where the overlapped connect may not have been posted yet.
func TestLocalTransportCloseImmediately(t *testing.T) {
	for i := 0; i < 25; i++ {
		params, err := NewSessionParams(uint64(i+40), uint32(os.Getpid()))
		if err != nil {
			t.Fatal(err)
		}
		tr, err := OpenLocalTransport(LocalTransportConfig{GamePID: uint32(os.Getpid()), Params: params})
		if err != nil {
			t.Fatalf("open transport: %v", err)
		}
		closeWithin(t, tr, 2*time.Second)
	}
}

// TestLocalTransportCloseMidConnect closes while a client is connected but has
// not sent Hello, so the server reader is blocked waiting for the handshake
// frame. Close must abort that read.
func TestLocalTransportCloseMidConnect(t *testing.T) {
	for i := 0; i < 10; i++ {
		tr := openTestTransport(t, uint64(i+60))
		params := tr.Params()
		client := dialPipe(t, params.Pipe)
		// Give the accept loop time to validate the PID and enter the Hello read.
		time.Sleep(30 * time.Millisecond)
		recvErr := make(chan error, 1)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, err := tr.Recv(ctx)
			recvErr <- err
		}()
		closeWithin(t, tr, 2*time.Second)
		select {
		case err := <-recvErr:
			if !errors.Is(err, ErrClosed) {
				t.Fatalf("Recv after close: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("Recv did not unblock after Close")
		}
		// Closing the client must not hang either.
		client.close()
	}
}

// TestLocalTransportCloseWhileServing closes a fully established session with
// both loops running and confirms the session-ended bookkeeping ran.
func TestLocalTransportCloseWhileServing(t *testing.T) {
	for i := 0; i < 10; i++ {
		tr := openTestTransport(t, uint64(i+70))
		params := tr.Params()
		client := dialPipe(t, params.Pipe)
		client.send(t, ICRLFrame{Kind: ICRLHello, Generation: params.Generation, Payload: params.Nonce[:]})
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		if err := tr.WaitReady(ctx); err != nil {
			cancel()
			t.Fatalf("wait ready: %v", err)
		}
		cancel()
		closeWithin(t, tr, 2*time.Second)
		if s := tr.Stats(); s.Connected {
			t.Fatalf("still connected after Close: %+v", s)
		}
		if s := tr.Stats(); s.Disconnects == 0 {
			t.Fatalf("disconnect not recorded: %+v", s)
		}
		client.close()
	}
}

// TestLocalTransportCloseRepeated covers repeated and concurrent Close calls
// racing the accept goroutine. Every call must return nil, promptly.
func TestLocalTransportCloseRepeated(t *testing.T) {
	for i := 0; i < 10; i++ {
		params, err := NewSessionParams(uint64(i+80), uint32(os.Getpid()))
		if err != nil {
			t.Fatal(err)
		}
		tr, err := OpenLocalTransport(LocalTransportConfig{GamePID: uint32(os.Getpid()), Params: params})
		if err != nil {
			t.Fatal(err)
		}
		const closers = 8
		var bad atomic.Int32
		var wg sync.WaitGroup
		wg.Add(closers)
		for c := 0; c < closers; c++ {
			go func() {
				defer wg.Done()
				if err := tr.Close(); err != nil {
					bad.Add(1)
				}
			}()
		}
		done := make(chan struct{})
		go func() { wg.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("concurrent Close calls did not all return")
		}
		if bad.Load() != 0 {
			t.Fatalf("%d concurrent Close calls returned an error", bad.Load())
		}
		// Idempotent afterwards.
		if err := tr.Close(); err != nil {
			t.Fatalf("second Close: %v", err)
		}
		if err := tr.Send(ICRLFrame{Kind: ICRLData, Channel: 0, Payload: []byte{1}}); !errors.Is(err, ErrClosed) {
			t.Fatalf("Send after Close: %v", err)
		}
	}
}

// TestLocalTransportCloseReleasesPipeName verifies the pipe name can be re-used
// by a new session once the previous transport is closed, i.e. the handles were
// really released.
func TestLocalTransportCloseReleasesPipeName(t *testing.T) {
	var params SessionParams
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		params, err = NewSessionParams(uint64(90+attempt), uint32(os.Getpid()))
		if err != nil {
			t.Fatal(err)
		}
		tr, err := OpenLocalTransport(LocalTransportConfig{GamePID: uint32(os.Getpid()), Params: params})
		if err != nil {
			t.Fatalf("open transport: %v", err)
		}
		closeWithin(t, tr, 2*time.Second)
	}
	// Re-create the same pipe name: it must succeed after the close.
	tr, err := OpenLocalTransport(LocalTransportConfig{GamePID: uint32(os.Getpid()), Params: params})
	if err != nil {
		t.Fatalf("re-open same pipe name after close: %v", err)
	}
	client := dialPipe(t, params.Pipe)
	defer client.close()
	client.send(t, ICRLFrame{Kind: ICRLHello, Generation: params.Generation, Payload: params.Nonce[:]})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := tr.WaitReady(ctx); err != nil {
		t.Fatalf("wait ready after re-open: %v", err)
	}
	closeWithin(t, tr, 2*time.Second)
}

// TestLocalTransportCloseWithoutClientNoGoroutineLeak closes many
// never-connected transports and checks the accept goroutines actually exit, so
// the UI-level regression (thousands of tests in one process) cannot accumulate
// stuck goroutines or thread handles.
func TestLocalTransportCloseWithoutClientNoGoroutineLeak(t *testing.T) {
	base := runtime.NumGoroutine()
	for i := 0; i < 100; i++ {
		params, err := NewSessionParams(uint64(i+100), uint32(os.Getpid()))
		if err != nil {
			t.Fatal(err)
		}
		tr, err := OpenLocalTransport(LocalTransportConfig{GamePID: uint32(os.Getpid()), Params: params})
		if err != nil {
			t.Fatalf("open transport: %v", err)
		}
		closeWithin(t, tr, 2*time.Second)
	}
	deadline := time.Now().Add(3 * time.Second)
	for runtime.NumGoroutine() > base+4 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := runtime.NumGoroutine(); n > base+4 {
		t.Fatalf("goroutines leaked: before=%d after=%d", base, n)
	}
}

func readFullErr(h windows.Handle, buf []byte) error {
	off := 0
	for off < len(buf) {
		var n uint32
		if err := windows.ReadFile(h, buf[off:], &n, nil); err != nil {
			return err
		}
		if n == 0 {
			return errors.New("pipe closed mid-frame")
		}
		off += int(n)
	}
	return nil
}

var _ = errors.Is

// ---------------------------------------------------------------------------
// P0-C / P0-D / P1-2 regression tests.

// handshake runs a full ICRL handshake against tr using client and waits for
// the server to mark the session connected.
func handshake(t *testing.T, tr *LocalTransport, client *pipeClient) {
	t.Helper()
	params := tr.Params()
	client.send(t, ICRLFrame{Kind: ICRLHello, Generation: params.Generation, Payload: params.Nonce[:]})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := tr.WaitReady(ctx); err != nil {
		t.Fatalf("wait ready: %v", err)
	}
}

// TestLocalTransportIdleThenBidirectional is the P0-C acceptance: after a long
// idle period with no traffic at all the pipe must still be open and forward
// frames in both directions (the old code cut every read at 30 s).
func TestLocalTransportIdleThenBidirectional(t *testing.T) {
	if testing.Short() {
		t.Skip("idle regression takes the full 90 s")
	}
	tr := openTestTransport(t, 101)
	client := dialPipe(t, tr.Params().Pipe)
	defer client.close()
	handshake(t, tr, client)

	// Wait longer than the old 30 s hard deadline without sending anything.
	time.Sleep(90 * time.Second)
	if s := tr.Stats(); !s.Connected || s.LastError != "" {
		t.Fatalf("idle session ended: %+v", s)
	}

	// DLL -> Go after the idle period.
	payload := []byte("after-idle")
	client.send(t, ICRLFrame{Kind: ICRLData, Channel: 0, Generation: tr.Params().Generation, Peer: 1, Payload: payload})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	f, err := tr.Recv(ctx)
	if err != nil || f.Kind != ICRLData || string(f.Payload) != string(payload) {
		t.Fatalf("recv after idle: %+v %v", f, err)
	}
	// Go -> DLL after the idle period.
	out := ICRLFrame{Kind: ICRLData, Channel: 1, Generation: tr.Params().Generation, Peer: 2, Payload: []byte("reply-after-idle")}
	if err := tr.Send(out); err != nil {
		t.Fatalf("send after idle: %v", err)
	}
	got := client.recv(t)
	if got.Kind != ICRLData || got.Channel != 1 || string(got.Payload) != string(out.Payload) {
		t.Fatalf("client recv after idle: %+v", got)
	}
}

// TestLocalTransportHalfFrameTimesOut verifies a started-but-unfinished frame
// is still bounded: a client that sends a partial header and then stops must
// not hold the session forever, and the session must end as a timeout rather
// than a clean Close.
func TestLocalTransportHalfFrameTimesOut(t *testing.T) {
	tr := openTestTransport(t, 102)
	tr.frameTimeout = 300 * time.Millisecond
	tr.firstTimeout = 300 * time.Millisecond
	client := dialPipe(t, tr.Params().Pipe)
	defer client.close()
	handshake(t, tr, client)

	// Send only 10 bytes of the 24-byte header of a Data frame, then stall.
	raw, err := EncodeICRL(ICRLFrame{Kind: ICRLData, Channel: 0, Generation: tr.Params().Generation, Peer: 1, Payload: []byte{1, 2, 3}})
	if err != nil {
		t.Fatal(err)
	}
	var n uint32
	if err := windows.WriteFile(client.h, raw[:10], &n, nil); err != nil {
		t.Fatal(err)
	}
	// The transport must end the session on its own within a few frame timeouts.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if s := tr.Stats(); !s.Connected && s.LastError != "" && s.Disconnects >= 1 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("half frame stalled session: %+v", tr.Stats())
}

// TestLocalTransportIdleDoesNotCountAsHalfFrame checks the idle read (no byte
// received at all) is never bounded, while a frame that starts mid-idle is.
func TestLocalTransportFirstFrameBound(t *testing.T) {
	tr := openTestTransport(t, 103)
	tr.firstTimeout = 200 * time.Millisecond
	client := dialPipe(t, tr.Params().Pipe)
	defer client.close()
	// Connect but never send Hello: the first frame must time out.
	select {
	case <-tr.done:
	case <-time.After(3 * time.Second):
		t.Fatal("missing first frame did not time out")
	}
	if s := tr.Stats(); s.Connected || !strings.Contains(s.LastError, "timed out") {
		t.Fatalf("expected first-frame timeout, got %+v", s)
	}
}

// TestLocalTransportSimultaneousClose closes both ends at the same moment and
// repeats it enough times to hit the accept/serve/Close interleavings.
func TestLocalTransportSimultaneousClose(t *testing.T) {
	for i := 0; i < 20; i++ {
		tr := openTestTransport(t, uint64(200+i))
		client := dialPipe(t, tr.Params().Pipe)
		handshake(t, tr, client)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); client.close() }()
		go func() { defer wg.Done(); _ = tr.Close() }()
		done := make(chan struct{})
		go func() { wg.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("simultaneous close hung")
		}
	}
}

// TestLocalTransportConcurrentCloseStress exercises concurrent Close,
// client-side disconnects and pending I/O across many transports (P0-D).
func TestLocalTransportConcurrentCloseStress(t *testing.T) {
	if testing.Short() {
		t.Skip("stress test")
	}
	var wg sync.WaitGroup
	const workers = 8
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < 25; i++ {
				params, err := NewSessionParams(uint64(1000+w*100+i), uint32(os.Getpid()))
				if err != nil {
					t.Error(err)
					return
				}
				tr, err := OpenLocalTransport(LocalTransportConfig{GamePID: uint32(os.Getpid()), Params: params, QueueFrames: 8})
				if err != nil {
					t.Error(err)
					return
				}
				tr.frameTimeout = 50 * time.Millisecond
				var client *pipeClient
				switch i % 4 {
				case 0: // no client at all
				case 1: // client connects, never sends Hello
					client = dialPipe(t, params.Pipe)
				case 2: // client completes handshake then stalls
					client = dialPipe(t, params.Pipe)
					client.send(t, ICRLFrame{Kind: ICRLHello, Generation: params.Generation, Payload: params.Nonce[:]})
					ctx, cancel := context.WithTimeout(context.Background(), time.Second)
					_ = tr.WaitReady(ctx)
					cancel()
				case 3: // client sends a partial header
					client = dialPipe(t, params.Pipe)
					var n uint32
					_ = windows.WriteFile(client.h, []byte("ICRL"), &n, nil)
				}
				// Race a close against the peer disconnecting.
				var cwg sync.WaitGroup
				cwg.Add(2)
				go func() { defer cwg.Done(); _ = tr.Close() }()
				go func() {
					defer cwg.Done()
					if client != nil {
						time.Sleep(time.Duration(i%3) * 5 * time.Millisecond)
						client.close()
					}
				}()
				cwg.Wait()
				if s := tr.Stats(); s.Connected {
					t.Errorf("still connected after Close: %+v", s)
				}
			}
		}(w)
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(60 * time.Second):
		t.Fatal("concurrent close stress hung")
	}
}

// TestLocalTransportSlowReaderRecovers is the P1-2 acceptance: a slow DLL
// reader with a small queue sheds Data frames (counted) without tearing the
// bridge down, and forwarding resumes as soon as the reader catches up.
func TestLocalTransportSlowReaderRecovers(t *testing.T) {
	tr := openTestTransport(t, 104) // QueueFrames = 8, control reserve = 4
	client := dialPipe(t, tr.Params().Pipe)
	defer client.close()
	handshake(t, tr, client)

	// Do not read from the client: fill the pipe and the send queue.
	const total = 64
	sent := 0
	for i := 0; i < total; i++ {
		f := ICRLFrame{Kind: ICRLData, Channel: 0, Generation: tr.Params().Generation, Peer: 1, Payload: []byte{byte(i)}}
		err := tr.Send(f)
		if err == nil {
			sent++
			continue
		}
		if !errors.Is(err, ErrLocalQueueFull) {
			t.Fatalf("send: %v", err)
		}
		if i == 0 {
			t.Fatal("first frame should fit")
		}
	}
	if sent == total {
		t.Fatalf("queue never filled; %d frames accepted", sent)
	}
	stats := tr.Stats()
	if stats.DroppedFrames == 0 || !stats.Connected || stats.LastError != "" {
		t.Fatalf("congestion must be counted without ending the session: %+v", stats)
	}
	// Control frames still have reserved capacity.
	pg := ICRLFrame{Kind: ICRLPeerGone, Generation: tr.Params().Generation, Payload: []byte{0, 0, 0, 7}}
	if err := tr.Send(pg); err != nil {
		t.Fatalf("control frame lost to congestion: %v", err)
	}

	// Now drain the client and confirm the session continues to forward.
	gotPeerGone := make(chan bool, 1)
	draining := make(chan struct{})
	go func() {
		defer close(draining)
		ok := false
		for i := 0; i < sent+1; i++ {
			hdr := make([]byte, ICRLHeaderSize)
			if err := readFullErr(client.h, hdr); err != nil {
				return
			}
			f, err := DecodeICRLHeader(hdr)
			if err != nil {
				return
			}
			if len(f.Payload) > 0 {
				if err := readFullErr(client.h, f.Payload); err != nil {
					return
				}
			}
			if f.Kind == ICRLPeerGone {
				ok = true
			}
		}
		gotPeerGone <- ok
	}()
	select {
	case <-draining:
	case <-time.After(5 * time.Second):
		t.Fatal("slow reader did not drain")
	}
	if !<-gotPeerGone {
		t.Fatal("reserved control frame did not arrive")
	}
	// After draining, new data flows again.
	marker := ICRLFrame{Kind: ICRLData, Channel: 3, Generation: tr.Params().Generation, Peer: 5, Payload: []byte("recovered")}
	if err := tr.Send(marker); err != nil {
		t.Fatalf("send after recovery: %v", err)
	}
	got := client.recv(t)
	if got.Kind != ICRLData || string(got.Payload) != "recovered" {
		t.Fatalf("post-congestion frame: %+v", got)
	}
	// DLL -> Go direction is unaffected.
	client.send(t, ICRLFrame{Kind: ICRLData, Channel: 0, Generation: tr.Params().Generation, Peer: 1, Payload: []byte("up")})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	f, err := tr.Recv(ctx)
	if err != nil || string(f.Payload) != "up" {
		t.Fatalf("reverse direction after congestion: %+v %v", f, err)
	}
}
