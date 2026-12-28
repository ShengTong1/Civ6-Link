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

func (*PinnedConn) ReadFromPinned([]byte) (int, *net.UDPAddr, error) {
	return 0, nil, errWindowsNIC
}
