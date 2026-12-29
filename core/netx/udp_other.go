//go:build !windows

package netx

import (
	"context"
	"net"
)

// PinnedConn has no usable instances on platforms without Winsock pinning.
type PinnedConn struct{}

func ListenPinnedUDP(context.Context, string, *net.UDPAddr, *ResolvedNIC) (*PinnedConn, error) {
	return nil, errWindowsNIC
}

func (*PinnedConn) Conn() *net.UDPConn { return nil }

func (*PinnedConn) WriteToPinned([]byte, *net.UDPAddr) (int, error) {
	return 0, errWindowsNIC
}

func (*PinnedConn) ReadFromPinned([]byte) (int, *net.UDPAddr, error) {
	return 0, nil, errWindowsNIC
}

func (*PinnedConn) CheckDestination(*net.UDPAddr) error { return errWindowsNIC }

func (*PinnedConn) Stats() (uint64, uint64, uint64) { return 0, 0, 0 }
