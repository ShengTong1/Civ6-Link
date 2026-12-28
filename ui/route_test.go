package ui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The guard is a pure decision over a sampled state so it can be tested
// without starting EasyTier, installing Wintun or injecting a process.
func TestRouteGuardMatrix(t *testing.T) {
	clear := routeState{}
	if blocked, _ := routeBlock(routeA, clear); blocked {
		t.Fatal("route A blocked on clean machine")
	}
	if blocked, _ := routeBlock(routeB, clear); blocked {
		t.Fatal("route B blocked on clean machine")
	}
	// Route A starting while route B injection is still loaded.
	blocked, reason := routeBlock(routeA, routeState{Injected: true})
	if !blocked || !strings.Contains(reason, "移除注入") || !strings.Contains(reason, "hookdll64.dll") {
		t.Fatalf("route A must be blocked while injected: %q", reason)
	}
	// Route A is allowed when the injecting binaries are present but nothing
	// is loaded (process stopped / unloaded).
	if blocked, _ := routeBlock(routeA, routeState{EasyTierRunning: true, WintunInstalled: true}); blocked {
		t.Fatal("route A blocked by its own running state")
	}
	// Route B starting while only one of the A pieces remains.
	blocked, reason = routeBlock(routeB, routeState{EasyTierRunning: true})
	if !blocked || !strings.Contains(reason, "easytier-core.exe") || !strings.Contains(reason, "路线 A") {
		t.Fatalf("route B must be blocked by easytier process: %q", reason)
	}
	blocked, reason = routeBlock(routeB, routeState{WintunInstalled: true})
	if !blocked || !strings.Contains(reason, "Wintun") {
		t.Fatalf("route B must be blocked by Wintun: %q", reason)
	}
	blocked, reason = routeBlock(routeB, routeState{EasyTierRunning: true, WintunInstalled: true})
	if !blocked || !strings.Contains(reason, "easytier-core.exe") || !strings.Contains(reason, "Wintun") {
		t.Fatalf("route B must list both blockers: %q", reason)
	}
	// Both tracks idle: B is allowed.
	if blocked, _ := routeBlock(routeB, routeState{}); blocked {
		t.Fatal("route B blocked on clean machine")
	}
	// Unknown targets fail closed.
	if blocked, _ := routeBlock("C", clear); !blocked {
		t.Fatal("unknown route must be blocked")
	}
}

// guardRoute must refuse to start while the other track is running. With no
// window say() only records the message; the boolean is what the UI uses.
func TestGuardRouteRefusesWithoutWindow(t *testing.T) {
	a := &app{}
	a.sample = func() routeState { return routeState{Injected: true} }
	if a.guardRoute(routeA) {
		t.Fatal("guardRoute allowed route A while injected")
	}
	if !strings.Contains(a.msg, "移除注入") {
		t.Fatalf("refusal reason missing: %q", a.msg)
	}
	a.sample = func() routeState { return routeState{EasyTierRunning: true} }
	if a.guardRoute(routeB) {
		t.Fatal("guardRoute allowed route B while EasyTier running")
	}
	a.sample = func() routeState { return routeState{} }
	if !a.guardRoute(routeA) || !a.guardRoute(routeB) {
		t.Fatal("guardRoute blocked a clean machine")
	}
}

// The persisted choice must round-trip and survive invalid file contents.
func TestRoutePreferencePersistence(t *testing.T) {
	dir := t.TempDir()
	old := routePrefPathVar
	routePrefPathVar = filepath.Join(dir, "route.txt")
	defer func() { routePrefPathVar = old }()
	if got := readRoutePref(); got != routeA {
		t.Fatalf("default choice = %q, want A", got)
	}
	if err := writeRoutePref(routeB); err != nil {
		t.Fatal(err)
	}
	if got := readRoutePref(); got != routeB {
		t.Fatalf("choice = %q, want B", got)
	}
	if err := writeRoutePref("bogus"); err != nil {
		t.Fatal(err)
	}
	if got := readRoutePref(); got != routeA {
		t.Fatalf("invalid choice = %q, want A", got)
	}
	if err := os.WriteFile(routePrefPathVar, []byte("B\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := readRoutePref(); got != routeB {
		t.Fatalf("choice with newline = %q, want B", got)
	}
}

// Real probes must not panic on this machine and must agree with the OS.
func TestLiveStateProbes(t *testing.T) {
	_ = processRunning("definitely-not-running-xyz.exe")
	if processRunning("explorer.exe") != processRunning("EXPLORER.EXE") {
		t.Fatal("process lookup must be case-insensitive")
	}
	_ = wintunInstalled()
	_, _ = (&app{}).injectionLoaded()
}
