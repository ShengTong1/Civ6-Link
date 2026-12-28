//go:build !windows

package relay

// Cross-platform stub for the ICRL named-pipe server. The local transport is a
// Windows-only feature (the DLL and the game only run on Windows); on other
// platforms OpenLocalTransport reports ErrLocalUnsupported so the rest of the
// package still compiles and its tests run everywhere.

import (
	"context"
	"errors"
)

// ErrLocalUnsupported is returned when the ICRL local transport is unavailable.
var ErrLocalUnsupported = errors.New("ICRL: local transport is only available on Windows")

// LocalTransportConfig configures OpenLocalTransport.
type LocalTransportConfig struct {
	GamePID     uint32
	Params      SessionParams
	QueueFrames int
}

// LocalTransport is a no-op placeholder on non-Windows platforms.
type LocalTransport struct{}

// OpenLocalTransport always fails on non-Windows platforms.
func OpenLocalTransport(LocalTransportConfig) (*LocalTransport, error) {
	return nil, ErrLocalUnsupported
}

func (t *LocalTransport) PipeName() string                    { return "" }
func (t *LocalTransport) Params() SessionParams               { return SessionParams{} }
func (t *LocalTransport) Send(ICRLFrame) error                { return ErrLocalUnsupported }
func (t *LocalTransport) Recv(context.Context) (ICRLFrame, error) {
	return ICRLFrame{}, ErrLocalUnsupported
}
func (t *LocalTransport) Stats() ICRLStats                    { return ICRLStats{} }
func (t *LocalTransport) WaitReady(context.Context) error     { return ErrLocalUnsupported }
func (t *LocalTransport) Close() error                        { return nil }
