package inject

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"golang.org/x/sys/windows"
)

// TestWriteConfigBytesConcurrent verifies that concurrent writers use unique
// temp files and never leave a half-written or mixed config behind.
func TestWriteConfigBytesConcurrent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ConfigFile)
	base := DefaultConfig()
	base.Role = "host"
	// Seed with a known-good config.
	if err := WriteConfig(path, base); err != nil {
		t.Fatal(err)
	}
	const writers = 8
	var wg sync.WaitGroup
	errs := make(chan error, writers)
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			c := base
			c.LogLevel = n % 4
			c.ConfigSeq = uint32(n)
			for j := 0; j < 20; j++ {
				b, err := json.MarshalIndent(c, "", "  ")
				if err != nil {
					errs <- err
					return
				}
				if err := WriteConfigBytes(path, append(b, '\n')); err != nil {
					errs <- err
					return
				}
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent write failed: %v", err)
	}
	// The final file must decode as a valid config (not a mix of two writers).
	got, err := ReadConfig(path)
	if err != nil {
		t.Fatalf("final config unreadable after concurrent writes: %v", err)
	}
	if got.Role != "host" {
		t.Fatalf("final config corrupted: %+v", got)
	}
	// No temp files may be left behind.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp-") {
			t.Fatalf("leftover temp file after concurrent writes: %s", e.Name())
		}
	}
}

// TestWriteConfigBytesFailureKeepsOld verifies that when the atomic replace
// fails, the previous file is left intact and no temp file remains.
func TestWriteConfigBytesFailureKeepsOld(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ConfigFile)
	old := []byte("{\"role\":\"host\",\"version\":2}\n")
	if err := os.WriteFile(path, old, 0600); err != nil {
		t.Fatal(err)
	}
	// Hold the destination open with no sharing so the rename cannot replace it.
	h, err := windows.CreateFile(
		windows.StringToUTF16Ptr(path),
		windows.GENERIC_READ,
		0, // no share: block rename/replace
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_ATTRIBUTE_NORMAL,
		0,
	)
	if err != nil {
		t.Fatalf("open exclusive handle: %v", err)
	}
	closed := false
	defer func() {
		if !closed {
			windows.CloseHandle(h)
		}
	}()

	if err := WriteConfigBytes(path, []byte("{\"role\":\"client\"}\n")); err == nil {
		t.Fatal("expected write to fail while the destination is locked")
	}
	// Release the lock before reading the old file back.
	windows.CloseHandle(h)
	closed = true
	// The old file must still be intact and readable.
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("old file gone after failed write: %v", err)
	}
	if string(got) != string(old) {
		t.Fatalf("old file changed after failed write: %q", got)
	}
	// No temp file may be left behind.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() != ConfigFile {
			t.Fatalf("leftover temp file after failed write: %s", e.Name())
		}
	}
}

// TestConfigRawFromPreservesForeign ensures unmodeled top-level fields (such as
// debug_block_p2p/debug_drop_direct the DLL understands) survive serialization.
func TestConfigRawFromPreservesForeign(t *testing.T) {
	c := DefaultConfig()
	c.Role = "host"
	modeled, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(modeled, &m); err != nil {
		t.Fatal(err)
	}
	m["debug_block_p2p"] = true
	m["debug_drop_direct"] = true
	m["some_future_key"] = "keep"
	oldRaw, _ := json.Marshal(m)

	out, err := ConfigRawFrom(c, oldRaw)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"debug_block_p2p", "debug_drop_direct", "some_future_key"} {
		if _, ok := got[k]; !ok {
			t.Fatalf("foreign field %q lost: %s", k, out)
		}
	}
	if got["debug_block_p2p"] != true || got["debug_drop_direct"] != true {
		t.Fatalf("foreign field value changed: %v", got)
	}
	// A modeled field that was changed in the new config must win over the old.
	c.LogLevel = 1
	out2, err := ConfigRawFrom(c, out)
	if err != nil {
		t.Fatal(err)
	}
	var got2 map[string]any
	if err := json.Unmarshal(out2, &got2); err != nil {
		t.Fatal(err)
	}
	if got2["log_level"].(float64) != 1 {
		t.Fatalf("modeled field not applied: %v", got2["log_level"])
	}
	if got2["debug_block_p2p"] != true {
		t.Fatalf("foreign field lost on second write: %v", got2)
	}
}

// TestRawDigestStable verifies digest equality and sensitivity.
func TestRawDigestStable(t *testing.T) {
	a := RawDigest([]byte("abc"))
	b := RawDigest([]byte("abc"))
	c := RawDigest([]byte("abd"))
	if a != b {
		t.Fatalf("digest not stable: %s != %s", a, b)
	}
	if a == c {
		t.Fatalf("digest not sensitive: %s == %s", a, c)
	}
	if len(a) != 64 {
		t.Fatalf("unexpected digest length: %d", len(a))
	}
	_ = fmt.Sprint(a)
}
