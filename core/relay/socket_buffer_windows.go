package relay

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

// getsockoptReadBuffer reads SO_RCVBUF for the given socket handle.
func getsockoptReadBuffer(fd int) (int, error) {
	var value int32
	size := int32(4)
	err := windows.Getsockopt(windows.Handle(fd), windows.SOL_SOCKET, windows.SO_RCVBUF,
		(*byte)(unsafe.Pointer(&value)), &size)
	return int(value), err
}
