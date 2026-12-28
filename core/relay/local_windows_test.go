//go:build windows

package relay

import (
	"context"
	"encoding/binary"
	"errors"
	"os"
	"sync"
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

var _ = errors.Is
