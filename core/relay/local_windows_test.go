//go:build windows

package relay

import (
	"context"
	"encoding/binary"
	"errors"
	"os"
	"runtime"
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

var _ = errors.Is
