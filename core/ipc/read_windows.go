package ipc

import (
	"errors"
	"fmt"
	"golang.org/x/sys/windows"
	"strings"
	"unsafe"
)

// Only the existing, versioned, read-only state channel is used.
var openMappingW = windows.NewLazySystemDLL("kernel32.dll").NewProc("OpenFileMappingW")

func openReadMapping(name string, access uint32) (windows.Handle, error) {
	if access != windows.FILE_MAP_READ {
		return 0, errors.New("仅允许读取状态")
	}
	p, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return 0, err
	}
	h, _, e := openMappingW.Call(uintptr(access), 0, uintptr(unsafe.Pointer(p)))
	if h == 0 {
		return 0, e
	}
	return windows.Handle(h), nil
}

// IsAdmin reports whether the current process token is elevated.
func IsAdmin() bool { return windows.GetCurrentProcessToken().IsElevated() }

// A second game instance is ambiguous. Do not mix two sessions.
func GamePID() (uint32, error) {
	h, e := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if e != nil {
		return 0, e
	}
	defer windows.CloseHandle(h)
	var ent windows.ProcessEntry32
	ent.Size = uint32(unsafe.Sizeof(ent))
	var id uint32
	for e = windows.Process32First(h, &ent); e == nil; e = windows.Process32Next(h, &ent) {
		switch strings.ToLower(windows.UTF16ToString(ent.ExeFile[:])) {
		case "civilizationvi.exe", "civilizationvi_dx12.exe":
			if id != 0 {
				return 0, fmt.Errorf("存在多个游戏实例，请只保留一局")
			}
			id = ent.ProcessID
		}
	}
	if !errors.Is(e, windows.ERROR_NO_MORE_FILES) {
		return 0, e
	}
	return id, nil
}
