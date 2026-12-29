package inject

import (
	"os"
	"path/filepath"
	"testing"

	"civlink/core/ipc"
)

func TestCurrentDLLVersion(t *testing.T) {
	if currentDLLVersion(nil) || currentDLLVersion(&ipc.Snapshot{DllVersion: 4<<8 | 1}) {
		t.Fatal("an absent or previous same-ABI build was accepted")
	}
	if !currentDLLVersion(&ipc.Snapshot{DllVersion: 4<<8 | 2}) {
		t.Fatal("the current DLL build was rejected")
	}
}

func TestPreflightNIC(t *testing.T) {
	path := filepath.Join(t.TempDir(), ConfigFile)
	if err := preflightNIC(path); err != nil {
		t.Fatalf("missing config should permit defaults: %v", err)
	}
	for _, config := range []string{
		"{",
		`{"nic_policy":"pinned","nic_adapter_id":"{00000000-0000-0000-0000-000000000000}"}`,
	} {
		if err := os.WriteFile(path, []byte(config), 0600); err != nil {
			t.Fatal(err)
		}
		if err := preflightNIC(path); err == nil {
			t.Fatalf("preflight accepted %q", config)
		}
	}
}
