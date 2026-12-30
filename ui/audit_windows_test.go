package ui

import (
	"civlink/core/netx"
	"github.com/lxn/win"
	"golang.org/x/sys/windows"
	"net/netip"
	"path/filepath"
	"testing"
)

func TestSelectionSnapshotAndRollback(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nic.json")
	var a app
	for _, id := range []string{"A", "B"} {
		sel := nicSelection{Mode: "pinned", AdapterID: id}
		if err := saveNICSelection(path, sel); err != nil {
			t.Fatal(err)
		}
		saved, err := loadNICSelection(path)
		if err != nil || saved != sel {
			t.Fatal(saved, err)
		}
		ip := netip.MustParseAddr("2408::" + id)
		n := &netx.ResolvedNIC{AdapterID: saved.AdapterID, IPv6: ip}
		cfg, err := buildIPv6DirectConfig(true, "", 0, n)
		if err != nil {
			t.Fatal(err)
		}
		a.pending.direct = cfg
		a.armed = true
		if got := a.shareAddress(true); got != ip.String() {
			t.Fatal(got)
		}
	}
	a.session = &playSession{request: a.pending}
	a.pending = startRequest{}
	if a.shareAddress(true) != "2408::b" {
		t.Fatal("lost session address")
	}
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	// Deny replacement while still permitting the UI to reload the saved row.
	h, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	err = saveNICSelection(path, nicSelection{Mode: "pinned", AdapterID: "A"})
	windows.CloseHandle(h)
	if err == nil {
		t.Fatal("replaced a locked selection")
	}
	saved, err := loadNICSelection(path)
	if err != nil || saved.AdapterID != "B" {
		t.Fatal(saved, err)
	}
	if _, err := resolveNICSelection(saved); err == nil {
		t.Fatal("missing adapter")
	}
	if err := saveNICSelection(path, nicSelection{}); err != nil {
		t.Fatal(err)
	}
	saved, err = loadNICSelection(path)
	if err != nil || !saved.IsAuto() {
		t.Fatal(saved, err)
	}
}

func TestBridgeExitBarrier(t *testing.T) {
	done := make(chan struct{})
	s := playSession{bridgeDone: done, cancelBridge: func() { go close(done) }}
	s.closeBridge()
	select {
	case <-done:
	default:
		t.Fatal("old bridge still running")
	}
	if s.bridgeDone != nil || s.cancelBridge != nil {
		t.Fatal("old bridge retained")
	}
}

func TestAccentTeardown(t *testing.T) {
	for _, first := range []int{0, 1} {
		d := &tableAccent{lv: [2]win.HWND{11, 12}, n: 2}
		tableAccentByLV[11] = d
		tableAccentByLV[12] = d
		dropTableAccent(d, first)
		if tableAccentOfLV(d.lv[1-first]) != d || d.n != 1 {
			t.Fatal("unrelated handle erased")
		}
		dropTableAccent(d, 1-first)
		if d.n != 0 || tableAccentOfLV(11) != nil || tableAccentOfLV(12) != nil {
			t.Fatal("leak")
		}
	}
}
