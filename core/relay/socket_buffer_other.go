//go:build !windows

package relay

import "syscall"

// getsockoptReadBuffer reads SO_RCVBUF for the given socket handle.
func getsockoptReadBuffer(fd int) (int, error) {
	return syscall.GetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_RCVBUF)
}
