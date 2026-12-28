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
)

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

// isPipeGoneError reports whether err means the pipe instance is no longer
// usable because the server end was closed or the client went away, as opposed
// to a genuine protocol/configuration failure.
func isPipeGoneError(err error) bool {
	return errors.Is(err, windows.ERROR_BROKEN_PIPE) ||
		errors.Is(err, windows.ERROR_PIPE_NOT_CONNECTED) ||
		errors.Is(err, windows.ERROR_NO_DATA) ||
		errors.Is(err, windows.ERROR_INVALID_HANDLE)
}

// LocalTransport is a running ICRL named-pipe server bound to one game process.
type LocalTransport struct {
	params   SessionParams
	gamePID  uint32
	pipePath string

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	// ioMu guards ioState; it is never held across a blocking call, so Close
	// and the accept/read/write paths can always make progress independently.
	//
	// ioState is the single owner of the pipe handle and the I/O event. Both
	// are created before OpenLocalTransport returns, so Close can never race a
	// half-created accept thread/handle (the accept goroutine only waits on
	// them). The pipe is opened for overlapped I/O so every wait is bounded
	// by the I/O event and cancellable with CancelIoEx while ioMu is held.
	ioMu    sync.Mutex
	ioState int
	handle  windows.Handle
	ioEvent windows.Handle

	// sendQ carries frames destined for the DLL; recvQ carries decoded frames
	// from the DLL to the caller. Both are bounded and cancellable.
	sendQ chan ICRLFrame
	recvQ chan ICRLFrame

	mu     sync.Mutex
	stats  ICRLStats
	closed bool
	// done is closed when the accept/serve goroutine exits (handshake failure,
	// client disconnect or Close) so WaitReady returns promptly.
	done chan struct{}
}

// Pipe handle lifecycle.
const (
	ioOpen     = iota // handle and I/O event are valid
	ioClosed          // both handles closed; OpenLocalTransport did not return
	ioShutdown        // terminal; never re-enter this state
)

// Tuning for the bounded waits. pipePollInterval bounds how long a read/write
// waits for the client before re-checking cancellation; pipeCancelInterval is
// the (tighter) poll used for the handshake/connect phase. Either way Close's
// cancel is picked up within one bounded slice, and pipeIOTimeout is the hard
// upper bound for a single stalled operation with no Close at all.
const (
	pipePollInterval   = 20 * time.Millisecond
	pipeCancelInterval = time.Millisecond
	pipeIOTimeout      = 30 * time.Second
)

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
	// FILE_FLAG_OVERLAPPED is mandatory: it lets every read/write on the server
	// side of the pipe be posted as an OVERLAPPED operation and cancelled with
	// CancelIoEx, so no goroutine is ever pinned in an uncancellable
	// synchronous wait. The client (DLL) side keeps using ordinary blocking
	// handles; that is fine - pipe handles are independently configured.
	flags := uint32(windows.PIPE_ACCESS_DUPLEX | windows.FILE_FLAG_OVERLAPPED | windows.PIPE_REJECT_REMOTE_CLIENTS)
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
	ev, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		_ = windows.CloseHandle(h)
		return nil, fmt.Errorf("ICRL: create pipe I/O event: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t := &LocalTransport{
		params: cfg.Params, gamePID: cfg.GamePID, pipePath: pipePath,
		handle: h, ioEvent: ev,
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

// Close stops the server, disconnects the client and releases the pipe. It is
// idempotent and safe to call concurrently, in any connection state (before a
// client attaches, mid-connect, mid-handshake or while serving) and repeatedly;
// it always returns in bounded time. WaitReady and Recv unblock with ErrClosed.
func (t *LocalTransport) Close() error {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return nil
	}
	t.closed = true
	t.mu.Unlock()

	// Signal cancellation first so the accept/serve and bridge goroutines stop
	// retrying, then make the pipe unusable: exitPipe aborts every posted
	// operation and closes the handles, which returns the accept wait and any
	// pending read/write promptly. The handles are owned from construction, so
	// there is no window where a freshly created accept wait is missed.
	t.cancel()
	t.exitPipe()
	t.wg.Wait()

	// Record the teardown so observers never see a stale "connected" state.
	t.mu.Lock()
	if t.stats.Connected {
		t.stats.Connected = false
		t.stats.Disconnects++
	}
	t.mu.Unlock()
	return nil
}

// exitPipe aborts outstanding overlapped I/O and closes the pipe. It is
// idempotent and safe to call concurrently.
func (t *LocalTransport) exitPipe() {
	t.ioMu.Lock()
	if t.ioState == ioOpen {
		_ = windows.CancelIoEx(t.handle, nil)
		_ = disconnectNamedPipe(t.handle)
		t.ioState = ioShutdown
	}
	h, ev := t.handle, t.ioEvent
	t.handle, t.ioEvent = 0, 0
	t.ioMu.Unlock()
	if h != 0 {
		_ = windows.CloseHandle(h)
	}
	if ev != 0 {
		_ = windows.CloseHandle(ev)
	}
}

// closePipeOnError closes the pipe after a fatal accept/reader failure. Close
// still works afterwards; it just finds the handles already released.
func (t *LocalTransport) closePipeOnError() {
	t.ioMu.Lock()
	if t.ioState != ioOpen {
		t.ioMu.Unlock()
		return
	}
	t.ioState = ioClosed
	h, ev := t.handle, t.ioEvent
	t.handle, t.ioEvent = 0, 0
	t.ioMu.Unlock()
	_ = windows.CloseHandle(h)
	_ = windows.CloseHandle(ev)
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
		// Releasing the pipe is what aborts any pending connect/read/write;
		// Close is a no-op afterwards. It also makes the handshake-failure and
		// PID-rejection paths deterministic instead of leaving an idle pipe.
		t.closePipeOnError()
		if !errors.Is(err, ErrClosed) {
			t.setError(err)
		}
		return
	}
	t.serve()
}

// accept waits for the DLL client to connect and validates its PID.
// ConnectNamedPipe is posted as an overlapped operation: the server handle is
// FILE_FLAG_OVERLAPPED, so the wait is bounded by the I/O event (polled so
// cancellation is noticed promptly) and cancelled by CancelIoEx in exitPipe.
// No thread handle bookkeeping is involved, so there is no window in which
// Close could miss a blocking thread.
func (t *LocalTransport) accept() error {
	t.ioMu.Lock()
	if t.ioState != ioOpen {
		t.ioMu.Unlock()
		return ErrClosed
	}
	h, ev := t.handle, t.ioEvent
	t.ioMu.Unlock()
	if t.ctx.Err() != nil {
		return ErrClosed
	}
	ov := new(windows.Overlapped)
	err := windows.ConnectNamedPipe(h, ov)
	switch {
	case err == nil:
		// The pipe is now connected. ConnectNamedPipe completes synchronously
		// (returns 0/ERROR_IO_PENDING) in practice, but tolerate a reported
		// success by collecting the operation normally.
		if err := t.waitOverlapped(ov, h, ev, pipeCancelInterval); err != nil {
			return err
		}
	case errors.Is(err, windows.ERROR_IO_PENDING):
		if err := t.waitOverlapped(ov, h, ev, pipeCancelInterval); err != nil {
			return err
		}
	case errors.Is(err, windows.ERROR_PIPE_CONNECTED):
		// A client connected between CreateNamedPipe and ConnectNamedPipe; the
		// pipe is usable immediately and no completion is pending.
	case errors.Is(err, windows.ERROR_NO_DATA):
		// A previous instance was connected and disconnected before it was
		// re-instanced; reconnect it and post the wait again.
		_ = disconnectNamedPipe(h)
		return t.accept()
	default:
		if t.ctx.Err() != nil || errors.Is(err, windows.ERROR_OPERATION_ABORTED) || isPipeGoneError(err) {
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

// waitOverlapped collects a posted overlapped operation on the pipe. It polls
// the I/O event every pollEvery (so cancellation is noticed promptly) and gives
// up after pipeIOTimeout. CancelIoEx from exitPipe makes GetOverlappedResult
// fail with ERROR_OPERATION_ABORTED, which maps to ErrClosed.
func (t *LocalTransport) waitOverlapped(ov *windows.Overlapped, h, ev windows.Handle, pollEvery time.Duration) error {
	deadline := time.Now().Add(pipeIOTimeout)
	var n uint32
	for {
		err := windows.GetOverlappedResult(h, ov, &n, false)
		if err == nil {
			return nil
		}
		switch {
		case errors.Is(err, windows.ERROR_OPERATION_ABORTED), errors.Is(err, windows.ERROR_HANDLE_EOF):
			return ErrClosed
		case errors.Is(err, windows.ERROR_IO_INCOMPLETE):
		default:
			return err
		}
		if t.ctx.Err() != nil || time.Now().After(deadline) {
			return ErrClosed
		}
		_, _ = windows.WaitForSingleObject(ev, uint32(pollEvery/time.Millisecond))
	}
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

// pipeIO runs fn as an overlapped operation on the pipe and waits for it in
// bounded, cancellable slices (see waitOverlapped). The completion count is
// stored in *bytes. It never touches the handle without ioMu, and never holds
// ioMu while waiting, so Close can always abort the operation.
func (t *LocalTransport) pipeIO(fn func(st *windows.Overlapped) error, bytes *uint32) error {
	t.ioMu.Lock()
	if t.ioState != ioOpen {
		t.ioMu.Unlock()
		return ErrClosed
	}
	h, ev := t.handle, t.ioEvent
	t.ioMu.Unlock()
	if t.ctx.Err() != nil {
		return ErrClosed
	}
	ov := new(windows.Overlapped)
	err := fn(ov)
	if err != nil && !errors.Is(err, windows.ERROR_IO_PENDING) {
		if errors.Is(err, windows.ERROR_OPERATION_ABORTED) || isPipeGoneError(err) {
			return ErrClosed
		}
		return err
	}
	if err := t.waitOverlapped(ov, h, ev, pipePollInterval); err != nil {
		return err
	}
	var n uint32
	if err := windows.GetOverlappedResult(h, ov, &n, false); err != nil {
		if errors.Is(err, windows.ERROR_OPERATION_ABORTED) || isPipeGoneError(err) {
			return ErrClosed
		}
		return err
	}
	*bytes = n
	return nil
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

// readFull reads exactly len(buf) bytes as a sequence of overlapped reads. The
// pipe is FILE_FLAG_OVERLAPPED, so ReadFile would be invalid without an
// OVERLAPPED structure; every wait is bounded by the I/O event and aborted by
// Close via CancelIoEx, so a stalled client can never pin the reader forever.
func (t *LocalTransport) readFull(buf []byte) error {
	off := 0
	for off < len(buf) {
		var n uint32
		err := t.pipeIO(func(ov *windows.Overlapped) error {
			return windows.ReadFile(t.handle, buf[off:], &n, ov)
		}, &n)
		if err != nil {
			return err
		}
		if n == 0 {
			return ErrClosed
		}
		off += int(n)
	}
	return nil
}

func (t *LocalTransport) writeFull(buf []byte) error {
	off := 0
	for off < len(buf) {
		var n uint32
		err := t.pipeIO(func(ov *windows.Overlapped) error {
			return windows.WriteFile(t.handle, buf[off:], &n, ov)
		}, &n)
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
