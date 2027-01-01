package portable

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestCommand(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "联机 目录")
	t.Setenv("APPDATA", "old")
	t.Setenv("LOCALAPPDATA", "old")
	for _, args := range [][]string{nil, {"--smoke", "", `a b\`, `带"引号`, "&"}} {
		cmd, err := Command(dir, args)
		if err != nil {
			t.Fatal(err)
		}
		exe := filepath.Join(dir, "CivLink.exe")
		if cmd.Dir != dir || cmd.Path != exe || !reflect.DeepEqual(cmd.Args, append([]string{exe}, args...)) {
			t.Fatal(cmd.Args)
		}
		for key, name := range map[string]string{"APPDATA": "Roaming", "LOCALAPPDATA": "Local"} {
			path := filepath.Join(dir, "profile", name)
			info, err := os.Stat(path)
			if err != nil || !info.IsDir() {
				t.Fatalf("%s: %v", path, err)
			}
			found := false
			for _, item := range cmd.Environ() {
				if item == key+"="+path {
					found = true
				}
			}
			if !found || os.Getenv(key) != "old" {
				t.Fatal(key)
			}
		}
	}
}

func TestProfileBlocked(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "profile"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Command(dir, nil); err == nil {
		t.Fatal("expected profile error")
	}
}
