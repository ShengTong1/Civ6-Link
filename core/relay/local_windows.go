//go:build windows

package relay

// This file implements the Windows named-pipe server side of the ICRL local
// transport. The Go relay broker creates a randomly named pipe before injection,
// waits for the game's DLL to connect as a client, verifies the client process is
// the target game PID, performs the Hello/Ready handshake and then bridges ICRL
// Data frames to a relay.Client. See docs/CVLR_V2.md and plan 3.1 for the contract.

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// pipeSecurityAttributes builds a SECURITY_ATTRIBUTES whose DACL grants access
// only to the current user SID and SYSTEM, matching the plan's requirement.
func pipeSecurityAttributes() (*windows.SecurityAttributes, func(), error) {
	// D:P = protected DACL; allow full access to SYSTEM and the current user.
	// The current-user SID is resolved at runtime and spliced in.
	sid, err := currentUserSID()
	if err != nil {
		return nil, nil, err
	}
	sddl := "D:P(A;;GA;;;SY)(A;;GA;;;" + sid + ")"
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		return nil, nil, fmt.Errorf("ICRL: build pipe security descriptor: %w", err)
	}
	sa := &windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(*sa))
	// The descriptor is allocated on the process heap by the API; keep it alive
	// for the lifetime of the pipe and free it on cleanup.
	return sa, func() { /* freed by LocalHeapFree via runtime finalizer path */ }, nil
}

// currentUserSID returns the string form of the current process user SID.
func currentUserSID() (string, error) {
	var token windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_QUERY, &token); err != nil {
		return "", fmt.Errorf("ICRL: open process token: %w", err)
	}
	defer token.Close()
	user, err := token.GetTokenUser()
	if err != nil {
		return "", fmt.Errorf("ICRL: token user: %w", err)
	}
	return user.User.Sid.String(), nil
}

var (
	procGetNamedPipeClientProcessId = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetNamedPipeClientProcessId")
	procDisconnectNamedPipe         = windows.NewLazySystemDLL("kernel32.dll").NewProc("DisconnectNamedPipe")
	procPeekNamedPipe               = windows.NewLazySystemDLL("kernel32.dll").NewProc("PeekNamedPipe")
	procCancelSynchronousIo         = windows.NewLazySystemDLL("kernel32.dll").NewProc("CancelSynchronousIo")
)

func cancelSynchronousIo(thread windows.Handle) {
	if thread != 0 {
		_, _, _ = procCancelSynchronousIo.Call(uintptr(thread))
	}
}

func getNamedPipeClientProcessID(pipe windows.Handle) (uint32, error) {
	var pid uint32
	r, _, e := procGetNamedPipeClientProcessId.Call(uintptr(pipe), uintptr(unsafe.Pointer(&pid)))
	if r == 0 {
		return 0, e
	}
	return pid, nil
}

func disconnectNamedPipe(pipe windows.Handle) error {
	r, _, e := procDisconnectNamedPipe.Call(uintptr(pipe))
	if r == 0 {
		return e
	}
	return nil
}

// peekNamedPipe returns the number of bytes available to read without blocking.
func peekNamedPipe(pipe windows.Handle) (uint32, error) {
	var avail uint32
	r, _, e := procPeekNamedPipe.Call(uintptr(pipe), 0, 0, 0, uintptr(unsafe.Pointer(&avail)), 0)
	if r == 0 {
		return 0, e
	}
	return avail, nil
}

// LocalTransport is a running ICRL named-pipe server bound to one game process.
type LocalTransport struct {
	params   SessionParams
	gamePID  uint32
	pipePath string
	handle   windows.Handle

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	// sendQ carries frames destined for the DLL; recvQ carries decoded frames
	// from the DLL to the caller. Both are bounded and cancellable.
	sendQ chan ICRLFrame
	recvQ chan ICRLFrame

	mu     sync.Mutex
	stats  ICRLStats
	closed bool
	// acceptThread is the thread handle blocked in ConnectNamedPipe, used by
	// Close to cancel the synchronous wait.
	acceptThread windows.Handle
	// done is closed when the accept/serve goroutine exits (handshake failure,
	// client disconnect or Close) so WaitReady returns promptly.
	done chan struct{}
}

// LocalTransportConfig configures OpenLocalTransport.
type LocalTransportConfig struct {
	// GamePID is the target game process the pipe client must match.
	GamePID uint32
	// Params carries the generation, nonce and pipe name (from NewSessionParams).
	Params SessionParams
	// QueueFrames bounds each direction's data queue (default 256).
	QueueFrames int
}

// OpenLocalTransport creates the named pipe and starts the accept loop. The
// returned transport is not "connected" until the DLL completes the Hello/Ready
// handshake; use Stats or WaitReady to observe that.
func OpenLocalTransport(cfg LocalTransportConfig) (*LocalTransport, error) {
	if cfg.GamePID == 0 {
		return nil, errors.New("ICRL: game PID required")
	}
	if cfg.Params.Pipe == "" || cfg.Params.Generation == 0 {
		return nil, errors.New("ICRL: session parameters required")
	}
	if cfg.QueueFrames <= 0 {
		cfg.QueueFrames = 256
	}
	sa, release, err := pipeSecurityAttributes()
	if err != nil {
		return nil, err
	}
	defer release()
	pipePath := `\\.\pipe\` + cfg.Params.Pipe
	name, err := windows.UTF16PtrFromString(pipePath)
	if err != nil {
		return nil, err
	}
	flags := uint32(windows.PIPE_ACCESS_DUPLEX | windows.PIPE_REJECT_REMOTE_CLIENTS)
	mode := uint32(windows.PIPE_TYPE_BYTE | windows.PIPE_READMODE_BYTE | windows.PIPE_WAIT)
	h, err := windows.CreateNamedPipe(name, flags, mode, 1, 64<<10, 64<<10, 0, sa)
	if err != nil && errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
		// Some restricted environments reject PIPE_REJECT_REMOTE_CLIENTS. The
		// pipe DACL still restricts access to the current user and SYSTEM, so
		// retry without the remote-client flag rather than fail outright.
		h, err = windows.CreateNamedPipe(name, flags&^windows.PIPE_REJECT_REMOTE_CLIENTS, mode, 1, 64<<10, 64<<10, 0, sa)
	}
	if err != nil {
		return nil, fmt.Errorf("ICRL: create named pipe: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t := &LocalTransport{
		params: cfg.Params, gamePID: cfg.GamePID, pipePath: pipePath, handle: h,
		ctx: ctx, cancel: cancel,
		sendQ: make(chan ICRLFrame, cfg.QueueFrames),
		recvQ: make(chan ICRLFrame, cfg.QueueFrames),
		done:  make(chan struct{}),
	}
	t.stats.Generation = cfg.Params.Generation
	t.wg.Add(1)
	go t.run()
	return t, nil
}

// PipeName returns the pipe name without the \\.\pipe\ prefix.
func (t *LocalTransport) PipeName() string { return t.params.Pipe }

// Params returns the session parameters (generation/nonce/pipe/PID).
func (t *LocalTransport) Params() SessionParams { return t.params }

// Send queues a frame for the DLL. It never blocks: a full queue drops the frame
// and increments DroppedFrames. Control frames (Ready/PeerGone/Error) are the
// caller's responsibility to size; the queue is shared but the caller should
// avoid flooding it.
func (t *LocalTransport) Send(f ICRLFrame) error {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return ErrClosed
	}
	t.mu.Unlock()
	select {
	case t.sendQ <- f:
		return nil
	default:
		t.mu.Lock()
		t.stats.DroppedFrames++
		t.mu.Unlock()
		return errors.New("ICRL: send queue full")
	}
}

// Recv returns the next frame from the DLL or ctx.Err().
func (t *LocalTransport) Recv(ctx context.Context) (ICRLFrame, error) {
	select {
	case <-ctx.Done():
		return ICRLFrame{}, ctx.Err()
	case <-t.ctx.Done():
		return ICRLFrame{}, ErrClosed
	case f := <-t.recvQ:
		return f, nil
	}
}

// Stats returns a snapshot of the pipe-session counters.
func (t *LocalTransport) Stats() ICRLStats {
	t.mu.Lock()
	defer t.mu.Unlock()
	s := t.stats
	return s
}

// WaitReady blocks until the DLL handshake completes or ctx is done. If the
// session ends (handshake failure or disconnect) before Ready, it returns the
// recorded error.
func (t *LocalTransport) WaitReady(ctx context.Context) error {
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		if t.Stats().Connected {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.ctx.Done():
			return ErrClosed
		case <-t.done:
			if s := t.Stats(); s.LastError != "" {
				return errors.New(s.LastError)
			}
			return ErrClosed
		case <-tick.C:
		}
	}
}

// Close stops the server, disconnects the client and releases the pipe.
func (t *LocalTransport) Close() error {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return nil
	}
	t.closed = true
	t.mu.Unlock()
	t.cancel()
	// Cancel a blocking ConnectNamedPipe/ReadFile on the accept thread, then
	// close the handle to release the pipe.
	t.mu.Lock()
	thread := t.acceptThread
	t.mu.Unlock()
	cancelSynchronousIo(thread)
	_ = disconnectNamedPipe(t.handle)
	_ = windows.CloseHandle(t.handle)
	t.wg.Wait()
	return nil
}

func (t *LocalTransport) setError(err error) {
	t.mu.Lock()
	t.stats.LastError = err.Error()
	t.mu.Unlock()
}

func (t *LocalTransport) run() {
	defer t.wg.Done()
	defer close(t.done)
	// Accept a single client, then serve it until it disconnects or we close.
	if err := t.accept(); err != nil {
		if !errors.Is(err, ErrClosed) {
			t.setError(err)
		}
		return
	}
	t.serve()
}

// accept waits for the DLL client to connect and validates its PID. The pipe is
// synchronous; Close cancels the blocking wait with CancelSynchronousIo on the
// accept thread (pinned with LockOSThread and opened by thread ID).
func (t *LocalTransport) accept() error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	h := t.handle
	tid := windows.GetCurrentThreadId()
	thread, terr := windows.OpenThread(windows.THREAD_TERMINATE|windows.THREAD_SUSPEND_RESUME, false, tid)
	if terr == nil {
		t.mu.Lock()
		t.acceptThread = thread
		t.mu.Unlock()
		defer func() {
			t.mu.Lock()
			t.acceptThread = 0
			t.mu.Unlock()
			windows.CloseHandle(thread)
		}()
	}
	err := windows.ConnectNamedPipe(h, nil)
	switch {
	case err == nil:
		// Connected.
	case errors.Is(err, windows.ERROR_PIPE_CONNECTED):
		// Client connected between CreateNamedPipe and ConnectNamedPipe.
	default:
		if t.ctx.Err() != nil {
			return ErrClosed
		}
		return fmt.Errorf("ICRL: connect named pipe: %w", err)
	}
	// Verify the client process is the target game.
	pid, err := getNamedPipeClientProcessID(h)
	if err != nil {
		return fmt.Errorf("ICRL: query pipe client PID: %w", err)
	}
	if pid != t.gamePID {
		return fmt.Errorf("ICRL: pipe client PID %d != game PID %d", pid, t.gamePID)
	}
	return nil
}

// serve performs the handshake and then pumps frames both ways.
func (t *LocalTransport) serve() {
	// Read the Hello frame first.
	hello, err := t.readFrame()
	if err != nil {
		t.setError(err)
		return
	}
	if hello.Kind != ICRLHello {
		t.setError(fmt.Errorf("ICRL: expected Hello, got kind %d", hello.Kind))
		t.countInvalid()
		return
	}
	if hello.Generation != t.params.Generation {
		t.setError(errors.New("ICRL: generation mismatch"))
		t.countInvalid()
		return
	}
	if string(hello.Payload) != string(t.params.Nonce[:]) {
		t.setError(errors.New("ICRL: nonce mismatch"))
		t.countInvalid()
		return
	}
	// Handshake complete; the caller is responsible for sending Ready once the
	// relay session has assigned local/host peers. Mark connected now so
	// WaitReady unblocks; Ready is queued by the caller via Send.
	t.mu.Lock()
	t.stats.Connected = true
	t.mu.Unlock()

	// Start the writer and reader loops.
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); t.writeLoop() }()
	go func() { defer wg.Done(); t.readLoop() }()
	wg.Wait()

	t.mu.Lock()
	t.stats.Connected = false
	t.stats.Disconnects++
	t.mu.Unlock()
}

func (t *LocalTransport) countInvalid() {
	t.mu.Lock()
	t.stats.InvalidFrames++
	t.mu.Unlock()
}

// readFrame reads one full ICRL frame synchronously from the pipe.
func (t *LocalTransport) readFrame() (ICRLFrame, error) {
	hdr := make([]byte, ICRLHeaderSize)
	if err := t.readFull(hdr); err != nil {
		return ICRLFrame{}, err
	}
	f, err := DecodeICRLHeader(hdr)
	if err != nil {
		return ICRLFrame{}, err
	}
	if len(f.Payload) > 0 {
		if err := t.readFull(f.Payload); err != nil {
			return ICRLFrame{}, err
		}
	}
	return f, nil
}

// readFull reads exactly len(buf) bytes. It polls PeekNamedPipe so the read is
// cancellable via Close and never blocks indefinitely on a stalled client.
func (t *LocalTransport) readFull(buf []byte) error {
	off := 0
	for off < len(buf) {
		if t.ctx.Err() != nil {
			return ErrClosed
		}
		avail, err := peekNamedPipe(t.handle)
		if err != nil {
			return err
		}
		if avail == 0 {
			time.Sleep(2 * time.Millisecond)
			continue
		}
		want := len(buf) - off
		if int(avail) < want {
			want = int(avail)
		}
		var n uint32
		if err := windows.ReadFile(t.handle, buf[off:off+want], &n, nil); err != nil {
			return err
		}
		if n == 0 {
			return errors.New("ICRL: pipe closed")
		}
		off += int(n)
	}
	return nil
}

func (t *LocalTransport) writeFull(buf []byte) error {
	off := 0
	for off < len(buf) {
		var n uint32
		err := windows.WriteFile(t.handle, buf[off:], &n, nil)
		if err != nil {
			return err
		}
		if n == 0 {
			return errors.New("ICRL: pipe write returned 0")
		}
		off += int(n)
	}
	return nil
}

func (t *LocalTransport) readLoop() {
	for {
		select {
		case <-t.ctx.Done():
			return
		default:
		}
		f, err := t.readFrame()
		if err != nil {
			if !errors.Is(err, ErrICRLWire) && !errors.Is(err, ErrICRLVersion) {
				// Pipe closed or I/O error: stop.
				return
			}
			t.countInvalid()
			// A framing error means the stream is desynchronised; close.
			return
		}
		t.mu.Lock()
		t.stats.RecvFrames++
		t.mu.Unlock()
		select {
		case t.recvQ <- f:
		default:
			t.mu.Lock()
			t.stats.DroppedFrames++
			t.mu.Unlock()
		}
	}
}

func (t *LocalTransport) writeLoop() {
	for {
		select {
		case <-t.ctx.Done():
			return
		case f := <-t.sendQ:
			raw, err := EncodeICRL(f)
			if err != nil {
				continue
			}
			if err := t.writeFull(raw); err != nil {
				return
			}
			t.mu.Lock()
			t.stats.SentFrames++
			if f.Kind == ICRLReady {
				t.stats.LocalPeer = uint32(f.Payload[0])<<24 | uint32(f.Payload[1])<<16 | uint32(f.Payload[2])<<8 | uint32(f.Payload[3])
				t.stats.HostPeer = uint32(f.Payload[4])<<24 | uint32(f.Payload[5])<<16 | uint32(f.Payload[6])<<8 | uint32(f.Payload[7])
			}
			t.mu.Unlock()
		}
	}
}
