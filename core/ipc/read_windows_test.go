package ipc

import (
	"fmt"
	"golang.org/x/sys/windows"
	"os"
	"testing"
	"time"
	"unsafe"
)

// The fixture publishes an owned mapping with the test process's PID.
// It never opens or alters another process.
func TestPublishedSnapshot(t *testing.T) {
	pid := uint32(os.Getpid())
	name, _ := windows.UTF16PtrFromString(fmt.Sprintf("Local\\InjCiv6State_%d", pid))
	h, e := windows.CreateFileMapping(windows.InvalidHandle, nil, windows.PAGE_READWRITE, 0, StateSize, name)
	if e != nil {
		t.Fatal(e)
	}
	defer windows.CloseHandle(h)
	addr, e := windows.MapViewOfFile(h, windows.FILE_MAP_WRITE, 0, 0, StateSize)
	if e != nil {
		t.Fatal(e)
	}
	defer windows.UnmapViewOfFile(addr)
	src := (*rawState)(ptrFromAddr(addr))
	if unsafe.Sizeof(*src) != StateSize {
		t.Fatal("unexpected layout")
	}
	var r StateReader
	defer r.Close()
	if _, err := r.Read(pid); err == nil {
		t.Fatal("invalid magic accepted")
	}
	*src = rawState{Pid: pid, Magic: IPCMagic, StructSize: StateSize}
	for _, version := range []uint32{2, IPCABIVersion + 1} {
		src.AbiVersion = version
		if _, err := r.Read(pid); err == nil {
			t.Fatalf("accepted incompatible ABI %d", version)
		}
	}
	src.AbiVersion = IPCABIVersion
	src.Seq = 2
	src.LastUpdateUnixMs = uint64(time.Now().UnixMilli())
	src.PeerCount = 3
	src.Flags = FlagLobbyActive
	src.NICMode, src.NICStatus, src.NICIfIndex4, src.NICDrops = 1, 1, 7, 2
	for i := 0; i < 3; i++ {
		src.Peers[i] = rawPeer{State: PeerConnected, Vip: [4]byte{192, 0, 2, byte(i + 1)}, RttMs: uint16(30 + i)}
	}
	snap, e := r.Read(pid)
	if e != nil || len(snap.Peers) != 3 || snap.Peers[2].RTT != 32 || !snap.Alive || !snap.Has(FlagLobbyActive) {
		t.Fatal(snap, e)
	}
	if snap.NICMode != 1 || snap.NICStatus != 1 || snap.NICIfIndex4 != 7 || snap.NICDrops != 2 {
		t.Fatalf("did not decode NIC state: %+v", snap)
	}
	src.Seq = 3
	if _, err := r.Read(pid); err == nil {
		t.Fatal("incomplete write accepted")
	}
	src.Seq = 4
	src.LastUpdateUnixMs -= 5000
	snap, e = r.Read(pid)
	if e != nil || snap.Alive {
		t.Fatal("stale snapshot")
	}
	src.Seq = 6
	src.LastUpdateUnixMs = uint64(time.Now().UnixMilli())
	snap, e = r.Read(pid)
	if e != nil || !snap.Alive {
		t.Fatal("did not recover")
	}
}
