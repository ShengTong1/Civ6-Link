package inject

import (
	"civlink/core/ipc"
	"civlink/core/netx"
	"net/netip"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestFamilyAndHookStages(t *testing.T) {
	n := &netx.ResolvedNIC{IPv6: netip.MustParseAddr("2408::1")}
	if checkFamily("ipv6", n) != nil || checkFamily("ipv4", n) == nil {
		t.Fatal("v6 only")
	}
	n.IPv4 = netip.MustParseAddr("10.0.0.1")
	n.IPv6 = netip.Addr{}
	if checkFamily("ipv6", n) == nil || checkFamily("auto", n) != nil {
		t.Fatal("v4 only")
	}
	s := &ipc.Snapshot{PID: 123, DllVersion: 4<<8 | 2, LastUpdate: time.Now(), DllState: ipc.DllReady, Flags: ipc.FlagHooksActive}
	if ready, err := HookStatus(s, 123); ready || err != nil {
		t.Fatal(ready, err)
	}
	s.Flags |= ipc.FlagGameSocketActive
	if ready, err := HookStatus(s, 123); !ready || err != nil {
		t.Fatal(ready, err)
	}
	s.NICStatus = ipc.NICStatusFailed
	if _, err := HookStatus(s, 123); err == nil {
		t.Fatal("failed NIC")
	}
	s.NICStatus = ipc.NICStatusOK
	s.Mode = 1
	if _, err := HookStatus(s, 123); err == nil {
		t.Fatal("missing IPv6 companion")
	}
	s.Flags |= ipc.FlagIPv6Ready
	if ready, err := HookStatus(s, 123); !ready || err != nil {
		t.Fatal(ready, err)
	}
	for _, flag := range []uint32{ipc.FlagConfigError, ipc.FlagResolveFailed} {
		s.Flags |= flag
		if _, err := HookStatus(s, 123); err == nil {
			t.Fatal(flag)
		}
		s.Flags &^= flag
	}
	if _, err := HookStatus(s, 456); err == nil {
		t.Fatal("wrong PID")
	}
	s.LastUpdate = time.Now().Add(-time.Minute)
	if _, err := HookStatus(s, 123); err == nil {
		t.Fatal("stale")
	}
}

func TestReleaseBinding(t *testing.T) {
	dir := os.Getenv("CIVLINK_TEST_RELEASE")
	if dir == "" {
		t.Skip("requires linked release artifacts")
	}
	tool := Tools(filepath.Join(t.TempDir(), "CivLink.exe"))
	for _, f := range []string{tool.Injector, tool.DLL} {
		data, err := os.ReadFile(filepath.Join(dir, filepath.Base(f)))
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(f, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := tool.VerifyChecksums(); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{tool.Injector, tool.DLL} {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		data[0] ^= 1
		if err = os.WriteFile(f, data, 0600); err != nil {
			t.Fatal(err)
		}
		if tool.VerifyChecksums() == nil {
			t.Fatal("tampered", f)
		}
		data[0] ^= 1
		if err = os.WriteFile(f, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
}
