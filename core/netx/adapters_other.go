//go:build !windows

package netx

import "errors"

var errWindowsNIC = errors.New("adapter enumeration and UDP interface pinning require Windows")

func ListAdapters() ([]AdapterInfo, error) {
	return nil, errWindowsNIC
}

func ListLocalAddrs(string, bool, string) ([]LocalAddr, error) {
	return nil, errWindowsNIC
}

func ListSessionAdapters() ([]SessionAdapter, error) {
	return nil, errWindowsNIC
}
