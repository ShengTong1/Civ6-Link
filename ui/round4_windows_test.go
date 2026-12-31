package ui

import (
	"bytes"
	"civlink/core/inject"
	"civlink/core/ipc"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestAttachConfigDestination(t *testing.T) {
	for _, name := range []string{"direct", "cloud", "direct-readonly", "cloud-readonly"} {
		t.Run(name, func(t *testing.T) {
			cwd := t.TempDir()
			if strings.HasSuffix(name, "readonly") {
				user, err := windows.GetCurrentProcessToken().GetTokenUser()
				if err != nil {
					t.Fatal(err)
				}
				sid := "*" + user.User.Sid.String()
				acl := func(args ...string) {
					t.Helper()
					if err := exec.Command("icacls.exe", append([]string{cwd}, args...)...).Run(); err != nil {
						t.Fatal(err)
					}
				}
				acl("/deny", sid+":(WD)")
				t.Cleanup(func() { acl("/remove:d", sid) })
				if err := os.WriteFile(filepath.Join(cwd, "probe"), nil, 0600); !os.IsPermission(err) {
					t.Fatalf("expected read-only cwd: %v", err)
				}
			}
			wd, err := os.Getwd()
			if err != nil {
				t.Fatal(err)
			}
			if err = os.Chdir(cwd); err != nil {
				t.Fatal(err)
			}
			defer os.Chdir(wd)
			cfg := inject.DefaultConfig()
			cfg.Role = "client"
			cfg.HostAddress = "example.invalid"
			cloud := strings.HasPrefix(name, "cloud")
			if cloud {
				cfg, err = inject.CloudConfig(inject.CloudParams{Role: "client", Pipe: "test", Generation: 1, BrokerPID: 123, Nonce: strings.Repeat("0", 32)})
				if err != nil {
					t.Fatal(err)
				}
			}
			s := playSession{request: startRequest{cloud: cloud}}
			for i := 1; i <= 2; i++ {
				game := inject.Game{Exe: filepath.Join(t.TempDir(), "dummy.exe")}
				p := inject.ConfigPath(game.Exe)
				cfg.ConfigSeq = uint32(i * 10)
				if !cloud {
					s.request.direct = cfg
				}
				if i == 1 {
					if err := os.WriteFile(p, jsonWithForeign(inject.DefaultConfig(), map[string]any{"debug_drop_direct": true}), 0600); err != nil {
						t.Fatal(err)
					}
				}
				if err := s.writeConfig(game.Exe, cfg); err != nil {
					t.Fatal(err)
				}
				b, err := os.ReadFile(p)
				if err != nil || inject.RawDigest(b) != s.configDigest || i == 1 && !bytes.Contains(b, []byte("debug_drop_direct")) {
					t.Fatal("wrong snapshot", err)
				}
				if got, err := inject.ReadConfig(p); err != nil || got != cfg {
					t.Fatal("wrong fields", err)
				}
				if !cloud {
					s.game = game
					s.process = windows.CurrentProcess()
					next := cfg
					next.ConfigSeq++
					if err := s.writeDirect(next); err != nil {
						t.Fatal(err)
					}
					if got, err := inject.ReadConfig(p); err != nil || got != next {
						t.Fatal("wrong reload", err)
					}
				}
				s.game, s.process = inject.Game{}, 0
			}
			if files, err := os.ReadDir(cwd); err != nil || len(files) != 0 {
				t.Fatal("cwd changed", err)
			}
		})
	}
}

func TestAttachRejectsInvalidConfig(t *testing.T) {
	var s playSession
	c := inject.DefaultConfig()
	exe := filepath.Join(t.TempDir(), "dummy.exe")
	if s.writeConfig("", c) == nil {
		t.Fatal("accepted empty exe")
	}
	c.Role = "bad"
	if s.writeConfig(exe, c) == nil {
		t.Fatal("accepted invalid config")
	}
}

func TestReloadDuringReplacement(t *testing.T) {
	c := inject.DefaultConfig()
	c.Role = "host"
	s := newReloadSession(t, c)
	if err := s.writeConfig(s.game.Exe, c); err != nil {
		t.Fatal(err)
	}
	p := inject.ConfigPath(s.game.Exe)
	lock, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	done := make(chan error, 1)
	next := c
	next.ConfigSeq++
	go func() { done <- s.writeDirect(next) }()
	until := time.Now().Add(2 * time.Second)
	for {
		m, _ := filepath.Glob(p + ".tmp-*")
		if len(m) > 0 {
			break
		}
		if time.Now().After(until) {
			t.Fatal("no temp")
		}
		runtime.Gosched()
	}
	external := jsonWithForeign(c, map[string]any{"debug_drop_direct": true})
	if err := os.WriteFile(p, external, 0600); err != nil {
		t.Fatal(err)
	}
	lock.Close()
	if err := <-done; err == nil {
		t.Fatal("expected conflict")
	}
	if b, err := os.ReadFile(p); err != nil || !bytes.Equal(b, external) {
		t.Fatal("external edit lost", err)
	}
	if files, err := os.ReadDir(filepath.Dir(p)); err != nil || len(files) != 1 {
		t.Fatal("temporary files remain", err)
	}
}

func TestReloadCompetingSessions(t *testing.T) {
	c := inject.DefaultConfig()
	c.Role = "host"
	a := newReloadSession(t, c)
	if err := a.writeConfig(a.game.Exe, c); err != nil {
		t.Fatal(err)
	}
	b := &playSession{request: a.request, game: a.game, process: a.process, configDigest: a.configDigest}
	start := make(chan struct{})
	results := make(chan uint32, 2)
	for i, s := range []*playSession{a, b} {
		next := c
		next.ConfigSeq += uint32(i + 1)
		go func(s *playSession) {
			<-start
			if s.writeDirect(next) != nil {
				results <- 0
				return
			}
			results <- next.ConfigSeq
		}(s)
	}
	close(start)
	x, y := <-results, <-results
	got, err := inject.ReadConfig(inject.ConfigPath(a.game.Exe))
	if err != nil || (x == 0) == (y == 0) || got.ConfigSeq != x+y {
		t.Fatal(x, y, got.ConfigSeq, err)
	}
}

func TestDNSWarningRecovers(t *testing.T) {
	snap := &ipc.Snapshot{PID: 123, DllVersion: 4<<8 | 2, LastUpdate: time.Now(), DllState: ipc.DllReady, Flags: ipc.FlagHooksActive | ipc.FlagSearching | ipc.FlagResolveFailed, LastError: "DNS unavailable"}
	if _, hint, err := sessionStatus(snap, 123, false); err != nil || hint != snap.LastError {
		t.Fatal(hint, err)
	}
	snap.Flags &^= ipc.FlagResolveFailed
	snap.LastError = ""
	if ready, hint, err := sessionStatus(snap, 123, false); !ready || err != nil || hint != "" {
		t.Fatal(ready, hint, err)
	}
	snap.DllState = ipc.DllError
	snap.Flags |= ipc.FlagResolveFailed
	snap.LastError = "terminal"
	if _, _, err := sessionStatus(snap, 123, false); err == nil {
		t.Fatal("ignored terminal failure")
	}
}
