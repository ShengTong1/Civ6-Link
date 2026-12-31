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
	procCancelIoEx                  = windows.NewLazySystemDLL("kernel32.dll").NewProc("CancelIoEx")
)

// cancelIoEx cancels the pending overlapped I/O bound to ov (or every request
// on pipe when ov is nil) without waiting for completion. The completion is
// still delivered to the event and GetOverlappedResult in the request owner.
func cancelIoEx(pipe windows.Handle, ov *windows.Overlapped) error {
	r, _, e := procCancelIoEx.Call(uintptr(pipe), uintptr(unsafe.Pointer(ov)))
	if r == 0 {
		if e == windows.ERROR_NOT_FOUND {
			return nil
		}
		return e
	}
	return nil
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

	// Pipe handle lifecycle. The pipe is opened for overlapped I/O so every
	// read, write and connect is posted as an OVERLAPPED request that owns its
	// own event and buffer. Only one pipe request exists at a time: the single
	// serve goroutine runs a request, and Close asks it to stop.
	//
	// closeMu guards the state transition and the pending request pointer. It
	// is held only for short bookkeeping and never across a wait: the owner of
	// the request (the serve goroutine) polls ioStop and cancellation, so the
	// handle is closed only after the final completion has been collected and
	// no request can reference it any more.
	closeMu sync.Mutex
	closed  bool
	handle  windows.Handle
	cur     *pipeRequest
	// ioStop is closed by Close to wake a pending request without touching the
	// request while another goroutine may still be submitting it.
	ioStop chan struct{}

	// Service bounds. Idle time between complete frames is unlimited; these
	// bound only phases where the peer is expected to make progress.
	connectTimeout time.Duration // wait for the DLL to connect
	firstTimeout   time.Duration // wait for the Hello header after connect
	frameTimeout   time.Duration // time to finish a started frame (header or payload)
	writeTimeout   time.Duration // a single write must complete within this
	pipePoll       time.Duration // cancellation/stop poll interval

	// sendQ carries frames destined for the DLL; recvQ carries decoded frames
	// from the DLL to the caller. Both are bounded and cancellable.
	sendQ chan ICRLFrame
	recvQ chan ICRLFrame
	// controlReserve is the share of sendQ kept for control frames.
	controlReserve int

	mu     sync.Mutex
	stats  ICRLStats
	// done is closed when the accept/serve goroutine exits (handshake failure,
	// client disconnect or Close) so WaitReady returns promptly.
	done chan struct{}

	// req is the single request object used by the serve goroutine for the
	// connect, handshake and write side. req.ov is published while an
	// operation is pending so Close can cancel it.
	req *pipeRequest
	// pipeBuf is reused by every frame read, so I/O buffers never move on the
	// heap between submission and completion.
	pipeBuf []byte
}

// Tuning for the bounded waits. Idle time between frames is not bounded: a
// player sitting in the lobby or a host with no guests keeps the pipe open.
// Only phases where the peer owes bytes are bounded (connect, first Hello
// header, and the completion of a started frame), plus each individual write.
const (
	pipeConnectTimeout = 60 * time.Second
	pipeFirstTimeout   = 15 * time.Second
	pipeFrameTimeout   = 15 * time.Second
	pipeWriteTimeout   = 15 * time.Second
	pipePollInterval   = 10 * time.Millisecond

	// defaultControlReserve is the share of the send queue kept for control
	// frames (Ready/PeerGone/Error/Disconnected).
	defaultControlReserve = 32
)

// LocalTransportConfig configures OpenLocalTransport.
type LocalTransportConfig struct {
	// GamePID is the target game process the pipe client must match.
	GamePID uint32
	// Params carries the generation, nonce and pipe name (from NewSessionParams).
	Params SessionParams
	// QueueFrames bounds the Data frames buffered per direction (default 256).
	// The send side additionally reserves a small share for control frames.
	QueueFrames int
}

// ErrLocalQueueFull is defined in local.go so the bridge compiles on every
// platform; see its documentation there.

// pipeRequest is one posted overlapped operation. It lives on the heap (it is
// allocated with new and passed through windows.Overlapped) and the request
// owner keeps it reachable until GetOverlappedResult has reaped the final
// completion, so the kernel never writes into a moved or dead structure.
type pipeRequest struct {
	ov   windows.Overlapped
	done windows.Handle // manual-reset event, stored in ov.HEvent
	_    uint64         // keeps the struct non-movable-sized and stable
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
	// FILE_FLAG_OVERLAPPED is mandatory: every read/write/connect on the server
	// side of the pipe is posted as an OVERLAPPED operation with its own event
	// and cancelled with CancelIoEx, so no goroutine is ever pinned in an
	// uncancellable synchronous wait. The client (DLL) side keeps using ordinary
	// blocking handles; pipe handles are independently configured.
	h, err := windows.CreateNamedPipe(name, localPipeFlags, localPipeMode, 1, 64<<10, 64<<10, 0, sa)
	if err != nil {
		return nil, fmt.Errorf("ICRL: create named pipe: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t := &LocalTransport{
		params: cfg.Params, gamePID: cfg.GamePID, pipePath: pipePath,
		handle: h,
		ctx:    ctx, cancel: cancel,
		ioStop: make(chan struct{}),
		sendQ:  make(chan ICRLFrame, cfg.QueueFrames+controlQueueSlots(cfg.QueueFrames)),
		recvQ:  make(chan ICRLFrame, cfg.QueueFrames),
		done:   make(chan struct{}),

		connectTimeout: pipeConnectTimeout,
		firstTimeout:   pipeFirstTimeout,
		frameTimeout:   pipeFrameTimeout,
		writeTimeout:   pipeWriteTimeout,
		pipePoll:       pipePollInterval,
		controlReserve: controlQueueSlots(cfg.QueueFrames),

		pipeBuf: make([]byte, ICRLHeaderSize+ICRLMaxData),
	}
	t.stats.Generation = cfg.Params.Generation
	t.wg.Add(1)
	go t.run()
	return t, nil
}

// controlQueueSlots is the part of the send queue reserved for control frames.
func controlQueueSlots(data int) int {
	return min(max(defaultControlReserve, data/8), data)
}

func isControlFrame(kind byte) bool { return kind != ICRLData }

// PipeName returns the pipe name without the \\.\pipe\ prefix.
func (t *LocalTransport) PipeName() string { return t.params.Pipe }

// Params returns the session parameters (generation/nonce/pipe/PID).
func (t *LocalTransport) Params() SessionParams { return t.params }

// Send queues a frame for the DLL. It never blocks. Control frames
// (Ready/PeerGone/Error/Disconnected) may use the reserved part of the queue;
// Data frames are shed once the data share is full and reported as
// ErrLocalQueueFull with DroppedFrames incremented. Congestion never closes
// the session; only a closed transport returns ErrClosed.
func (t *LocalTransport) Send(f ICRLFrame) error {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return ErrClosed
	}
	if isControlFrame(f.Kind) {
		select {
		case t.sendQ <- f:
			t.mu.Unlock()
			return nil
		default:
			t.stats.DroppedFrames++
			t.stats.DroppedControlFrames++
			t.mu.Unlock()
			return ErrLocalQueueFull
		}
	}
	if len(t.sendQ) >= cap(t.sendQ)-t.controlReserve {
		t.stats.DroppedFrames++
		t.mu.Unlock()
		return ErrLocalQueueFull
	}
	t.mu.Unlock()
	select {
	case t.sendQ <- f:
		return nil
	default:
		// The reserved area is filling up with control frames; shed this data
		// frame instead of waiting.
		t.mu.Lock()
		t.stats.DroppedFrames++
		t.mu.Unlock()
		return ErrLocalQueueFull
	}
}

// Recv returns the next frame from the DLL or ctx.Err().
func (t *LocalTransport) Recv(ctx context.Context) (ICRLFrame, error) {
	select {
	case <-ctx.Done():
		return ICRLFrame{}, ctx.Err()
	case <-t.ctx.Done():
		return ICRLFrame{}, ErrClosed
	case <-t.done:
		return ICRLFrame{}, ErrClosed
	case f := <-t.recvQ:
		return f, nil
	}
}

// Stats returns a snapshot of the pipe-session counters.
func (t *LocalTransport) Stats() ICRLStats {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.stats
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
	t.closed = true
	t.mu.Unlock()
	t.cancel()

	// Ask the pending pipe request to stop. ioStop is closed under closeMu once
	// no request can be submitted any more, and CancelIoEx is only called on a
	// request pointer that is published there, so Close never touches an
	// OVERLAPPED the serve goroutine may still be submitting.
	t.closeMu.Lock()
	select {
	case <-t.ioStop:
	default:
		close(t.ioStop)
	}
	req := t.cur
	t.closeMu.Unlock()
	if req != nil {
		_ = cancelIoEx(t.handle, req.overlapped())
	}

	// The serve goroutine reaps the final completion and closes the handle
	// before returning, so once wg.Wait returns the handle is released.
	t.wg.Wait()

	t.mu.Lock()
	if t.stats.Connected {
		t.stats.Connected = false
		t.stats.Disconnects++
	}
	t.mu.Unlock()
	return nil
}

func (r *pipeRequest) overlapped() *windows.Overlapped { return &r.ov }

// completed is the byte count the kernel recorded in the OVERLAPPED for the
// last finished operation (InternalHigh holds the transfer length).
func (r *pipeRequest) completed() uint32 { return uint32(r.ov.InternalHigh) }

// openRequest creates a request with its own manual-reset event bound to the
// OVERLAPPED structure. Completion of the operation signals the event; the
// zero-based offset is reset for every reuse.
func openRequest() (*pipeRequest, error) {
	ev, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return nil, fmt.Errorf("ICRL: create pipe I/O event: %w", err)
	}
	r := new(pipeRequest)
	r.done = ev
	r.ov.HEvent = ev
	return r, nil
}

func (r *pipeRequest) close() {
	if r == nil || r.done == 0 {
		return
	}
	_ = windows.CloseHandle(r.done)
	r.done = 0
	r.ov.HEvent = 0
}

// reset prepares the request for another operation: offset zero, event reset.
func (r *pipeRequest) reset() {
	r.ov.Offset = 0
	r.ov.OffsetHigh = 0
	r.ov.Internal = 0
	r.ov.InternalHigh = 0
	if r.done != 0 {
		_ = windows.ResetEvent(r.done)
	}
}

func (t *LocalTransport) setError(err error) {
	t.mu.Lock()
	t.stats.LastError = err.Error()
	t.mu.Unlock()
}

func (t *LocalTransport) run() {
	defer t.wg.Done()
	defer close(t.done)
	// The pipe handle is owned by this goroutine until it exits. Fatal accept or
	// handshake failures and normal shutdown both leave the loop and release
	// the handle here, after the last request has been reaped.
	defer func() { _ = windows.CloseHandle(t.handle) }()
	t.req, _ = openRequest()
	if t.req == nil {
		t.setError(errors.New("ICRL: create pipe I/O event"))
		return
	}
	defer t.req.close()

	// Accept a single client and validate its PID.
	err := t.accept()
	if err == nil {
		// Verify the client process is the target game before serving.
		var pid uint32
		pid, err = getNamedPipeClientProcessID(t.handle)
		if err == nil && pid != t.gamePID {
			err = fmt.Errorf("ICRL: pipe client PID %d != game PID %d", pid, t.gamePID)
		} else if err != nil {
			err = fmt.Errorf("ICRL: query pipe client PID: %w", err)
		}
	}
	if err != nil {
		t.disconnect()
		if t.ctx.Err() == nil && !errors.Is(err, ErrClosed) {
			t.setError(err)
		}
		return
	}
	t.serve()
}

// disconnect asks the kernel to drop the client end; the pending operations on
// the server handle are already stopped or will be reaped by their owner.
func (t *LocalTransport) disconnect() {
	_ = disconnectNamedPipe(t.handle)
}

// accept waits for the DLL client to connect. ConnectNamedPipe is posted as an
// overlapped request bound to the transport's request object; the connect is
// bounded by connectTimeout and stops promptly on Close no matter whether it
// was posted yet, because the wait polls the stop channel.
func (t *LocalTransport) accept() error {
	for {
		req := t.req
		req.reset()
		t.publish(req)
		err := windows.ConnectNamedPipe(t.handle, req.overlapped())
		if err == nil {
			// Completed synchronously; nothing is pending.
			t.unpublish()
			return nil
		}
		switch {
		case errors.Is(err, windows.ERROR_IO_PENDING):
			err = t.wait(req, t.connectTimeout)
			t.unpublish()
			if err != nil {
				return t.stopError(err)
			}
			var n uint32
			if err = windows.GetOverlappedResult(t.handle, req.overlapped(), &n, false); err != nil && !errors.Is(err, windows.ERROR_PIPE_CONNECTED) {
				return t.stopError(err)
			}
			return nil
		case errors.Is(err, windows.ERROR_PIPE_CONNECTED):
			// A client connected between CreateNamedPipe and ConnectNamedPipe;
			// the pipe is usable immediately and no completion is pending.
			t.unpublish()
			return nil
		case errors.Is(err, windows.ERROR_NO_DATA):
			// A previous instance was connected and disconnected before it was
			// re-instanced; disconnect it and post the wait again.
			t.unpublish()
			_ = disconnectNamedPipe(t.handle)
			continue
		default:
			t.unpublish()
			return t.stopError(err)
		}
	}
}

// publish records the request that is about to be submitted so Close can
// cancel it if it is already pending.
func (t *LocalTransport) publish(req *pipeRequest) {
	t.closeMu.Lock()
	t.cur = req
	t.closeMu.Unlock()
}

func (t *LocalTransport) unpublish() {
	t.closeMu.Lock()
	t.cur = nil
	t.closeMu.Unlock()
}

// published returns the request Close may cancel right now, if any.
func (t *LocalTransport) published() *pipeRequest {
	t.closeMu.Lock()
	defer t.closeMu.Unlock()
	return t.cur
}

// wait polls the request's event until it is signaled, the stop channel is
// closed, or timeout elapses (timeout <= 0 waits without a deadline). It
// returns nil when the operation completed, ErrClosed when stopped, or an
// error for a timeout/I/O failure. It never returns while the operation may
// still write to the request's OVERLAPPED or buffer: on timeout or stop it
// cancels the request through its own OVERLAPPED and reaps the final
// completion with GetOverlappedResult(..., true) before returning.
func (t *LocalTransport) wait(req *pipeRequest, timeout time.Duration) error {
	var deadline time.Time
	if timeout > 0 {
		deadline = time.Now().Add(timeout)
	}
	poll := int(max(t.pipePoll, time.Millisecond) / time.Millisecond)
	for {
		ms := poll
		if !deadline.IsZero() {
			left := time.Until(deadline)
			if left <= 0 {
				return t.reap(req, errRequestTimeout{})
			}
			ms = min(poll, int(max(left/time.Millisecond, 1)))
		}
		ev, _ := windows.WaitForSingleObject(req.done, uint32(ms))
		if ev == windows.WAIT_OBJECT_0 {
			var n uint32
			err := windows.GetOverlappedResult(t.handle, req.overlapped(), &n, false)
			if err != nil && errors.Is(err, windows.ERROR_IO_INCOMPLETE) {
				// The event was signaled but the completion has not been
				// finalized yet; keep polling.
				continue
			}
			return err
		}
		select {
		case <-t.ioStop:
			return t.reap(req, ErrClosed)
		case <-t.ctx.Done():
			return t.reap(req, ErrClosed)
		default:
		}
	}
}

// errRequestTimeout reports that a bounded phase expired without progress.
type errRequestTimeout struct{}

func (errRequestTimeout) Error() string { return "ICRL: pipe request timed out" }

// reap ends a request that is being abandoned: it cancels the pending
// operation through the request's own OVERLAPPED, then blocks until the
// kernel delivers the final completion so the request and its buffer are no
// longer referenced. When the operation had in fact completed the real result
// wins over the abandonment cause.
func (t *LocalTransport) reap(req *pipeRequest, cause error) error {
	_ = cancelIoEx(t.handle, req.overlapped())
	var n uint32
	err := windows.GetOverlappedResult(t.handle, req.overlapped(), &n, true)
	if err == nil {
		return nil
	}
	if !errors.Is(err, windows.ERROR_OPERATION_ABORTED) {
		// A real I/O error (peer gone) is more informative than the cause,
		// but a stop request still reports ErrClosed.
		if errors.Is(cause, ErrClosed) {
			return ErrClosed
		}
		return err
	}
	return cause
}

// stopError maps an I/O error to the transport's terminal error: ErrClosed
// when Close was requested or the pipe is gone, a timeout error for a bounded
// phase, or the raw error.
func (t *LocalTransport) stopError(err error) error {
	if err == nil {
		return nil
	}
	if t.ctx.Err() != nil {
		return ErrClosed
	}
	var timeout errRequestTimeout
	if errors.As(err, &timeout) {
		return err
	}
	if errors.Is(err, windows.ERROR_OPERATION_ABORTED) || errors.Is(err, windows.ERROR_HANDLE_EOF) || isPipeGoneError(err) {
		return ErrClosed
	}
	return err
}

// serve performs the handshake and then pumps frames both ways.
func (t *LocalTransport) serve() {
	// The first frame must be a Hello within firstTimeout of connecting.
	hello, err := t.readFrame(t.req, t.pipeBuf, t.firstTimeout)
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

	// The reader runs on its own goroutine because a read waits for the client
	// to send; the writer runs here. Each direction owns its request object
	// (event + OVERLAPPED) and its own buffer, so the two directions never
	// share kernel-visible memory. Whichever stops first ends the session: a
	// frame timeout, a broken pipe, or Close (which cancels the context and
	// stops every pending request through its own OVERLAPPED).
	readReq, err := openRequest()
	if err != nil {
		t.setError(err)
		t.cancel()
		return
	}
	defer readReq.close()
	readBuf := make([]byte, ICRLHeaderSize+ICRLMaxData)
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		t.readLoop(readReq, readBuf)
		// A terminal read (framing error, timeout or peer gone) closes the
		// session; cancel so the writer stops too. Close may already have
		// stopped this read through the shared stop channel.
		t.cancel()
		_ = cancelIoEx(t.handle, readReq.overlapped())
	}()
	t.writeLoop()
	t.cancel()
	if req := t.published(); req != nil {
		_ = cancelIoEx(t.handle, req.overlapped())
	}
	<-readDone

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

// readExact reads exactly len(buf) bytes. When timeout is zero the first byte
// is awaited without a bound (a session may idle indefinitely between
// frames); as soon as any byte arrives, the rest of the buffer must complete
// within frameTimeout. A non-zero timeout bounds the fill of the whole buffer
// from the start (the first Hello). Either way the request owner reaps the
// final completion before returning, so no buffer is ever left in the kernel.
func (t *LocalTransport) readExact(req *pipeRequest, buf []byte, timeout time.Duration) error {
	var deadline time.Time
	if timeout > 0 {
		deadline = time.Now().Add(timeout)
	}
	off := 0
	for off < len(buf) {
		req.reset()
		t.publish(req)
		// The completion count is only known after GetOverlappedResult; the
		// helper variable passed at submission time is not updated for a
		// pending operation, so read it back from the OVERLAPPED instead.
		var submitted uint32
		err := windows.ReadFile(t.handle, buf[off:], &submitted, req.overlapped())
		if err != nil && !errors.Is(err, windows.ERROR_IO_PENDING) {
			t.unpublish()
			return t.stopError(err)
		}
		waitErr := t.wait(req, remainUntil(deadline))
		t.unpublish()
		if waitErr != nil {
			return t.stopError(waitErr)
		}
		n := req.completed()
		if n == 0 {
			// GetOverlappedResult succeeded but nothing was transferred: the
			// pipe was closed by the peer.
			return ErrClosed
		}
		off += int(n)
		if off < len(buf) && deadline.IsZero() {
			// A frame has started; it must be finished within frameTimeout.
			deadline = time.Now().Add(t.frameTimeout)
		}
	}
	return nil
}

// remainUntil returns the time left until deadline, or 0 for no deadline.
func remainUntil(deadline time.Time) time.Duration {
	if deadline.IsZero() {
		return 0
	}
	return time.Until(deadline)
}

// readFrame reads one full ICRL frame from the pipe. timeout bounds the time
// from the first byte expected until the frame (header and payload) is
// complete; 0 waits indefinitely for a frame to start (normal idle time).
func (t *LocalTransport) readFrame(req *pipeRequest, buf []byte, timeout time.Duration) (ICRLFrame, error) {
	hdr := buf[:ICRLHeaderSize]
	if err := t.readExact(req, hdr, timeout); err != nil {
		return ICRLFrame{}, err
	}
	f, err := DecodeICRLHeader(hdr)
	if err != nil {
		return ICRLFrame{}, err
	}
	if len(f.Payload) > 0 {
		if err := t.readExact(req, f.Payload, t.frameTimeout); err != nil {
			return ICRLFrame{}, err
		}
	}
	return f, nil
}

// writeFull writes buf completely. Every submitted chunk must complete within
// writeTimeout, otherwise the write is cancelled and the session ends: a pipe
// writer blocked because the DLL stopped reading is a terminal condition.
func (t *LocalTransport) writeFull(req *pipeRequest, buf []byte) error {
	off := 0
	for off < len(buf) {
		req.reset()
		t.publish(req)
		var submitted uint32
		err := windows.WriteFile(t.handle, buf[off:], &submitted, req.overlapped())
		if err != nil && !errors.Is(err, windows.ERROR_IO_PENDING) {
			t.unpublish()
			return t.stopError(err)
		}
		waitErr := t.wait(req, t.writeTimeout)
		t.unpublish()
		if waitErr != nil {
			return t.stopError(waitErr)
		}
		n := req.completed()
		if n == 0 {
			return errors.New("ICRL: pipe write returned 0")
		}
		off += int(n)
	}
	return nil
}

func (t *LocalTransport) readLoop(req *pipeRequest, buf []byte) {
	for {
		select {
		case <-t.ctx.Done():
			return
		default:
		}
		f, err := t.readFrame(req, buf, 0)
		if err != nil {
			if t.ctx.Err() == nil {
				if errors.Is(err, ErrICRLWire) || errors.Is(err, ErrICRLVersion) {
					t.countInvalid()
				} else {
					t.setError(err)
				}
			}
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
			if err := t.writeFull(t.req, raw); err != nil {
				if t.ctx.Err() == nil {
					t.setError(err)
				}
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

const localPipeFlags = windows.PIPE_ACCESS_DUPLEX | windows.FILE_FLAG_OVERLAPPED
const localPipeMode = windows.PIPE_TYPE_BYTE | windows.PIPE_READMODE_BYTE | windows.PIPE_WAIT | windows.PIPE_REJECT_REMOTE_CLIENTS
