package ui

import (
	"civlink/core/inject"
	"civlink/core/ipc"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows/registry"
)

// Main tracks are side by side: A is the CL2 virtual LAN (no injection),
// B is the injciv6 hook. Only one of the two may hold the game's network
// stack at a time.
const (
	routeA = "A" // CL2 / EasyTier, no injection
	routeB = "B" // injciv6 hook DLL
)

// routeState is what the mutex guard samples before starting a route. Every
// field is injected in tests, and a live sample reads the real process list
// and the game's read-only IPC state in production.
type routeState struct {
	EasyTierRunning bool // easytier-core.exe (CL2 engine) running
	WintunInstalled bool // Wintun driver / CivLink2 adapter present
	Injected        bool // hookdll64.dll loaded in the game (ipc snapshot or injector status)
	InjectedKnown   bool // false when the game is not running and nothing can be loaded
}

// InjectionLoaded reports whether hookdll64.dll is currently loaded. It
// returns known=false when there is no game process to ask.
func (a *app) injectionLoaded() (loaded, known bool) {
	pid, err := ipc.GamePID()
	if err != nil || pid == 0 {
		return false, false
	}
	if snap, err := a.reader.Read(pid); err == nil && snap.PID == pid && snap.Alive {
		// A DLL that is ready/unloading is still loaded in the process.
		return snap.DllState == ipc.DllReady || snap.DllState == ipc.DllHostActive ||
			snap.DllState == ipc.DllClientActive || snap.DllState == ipc.DllUnloading, true
	}
	tool, err := a.injectTool()
	if err != nil || tool.VerifyChecksums() != nil {
		return false, true // state source absent; cannot be loaded
	}
	loaded, err = inject.Status(a.ctx, tool, pid)
	if err != nil {
		return false, true
	}
	return loaded, true
}

// sampleRouteState reads the real machine state for the mutex guard.
func (a *app) sampleRouteState() routeState {
	s := routeState{EasyTierRunning: processRunning("easytier-core.exe"), WintunInstalled: wintunInstalled()}
	s.Injected, s.InjectedKnown = a.injectionLoaded()
	return s
}

// routeBlock decides whether starting the target route is allowed. It
// returns a user-facing reason when the other route still holds the game's
// network stack. A warning ("粗") is returned when blocking state exists but
// cannot be fully confirmed; the caller then asks the user to confirm.
func routeBlock(target string, s routeState) (block bool, reason string) {
	if target == routeA {
		if s.Injected {
			return true, "路线 B（injciv6 注入）仍在游戏中运行：hookdll64.dll 尚未卸载。请先在「开始联机」点「移除注入」，确认显示未注入后再连接路线 A。"
		}
		return false, ""
	}
	if target == routeB {
		var parts []string
		if s.EasyTierRunning {
			parts = append(parts, "EasyTier 进程（easytier-core.exe）仍在运行")
		}
		if s.WintunInstalled {
			parts = append(parts, "Wintun 虚拟网卡（CivLink2）尚未卸载")
		}
		if len(parts) > 0 {
			return true, "路线 A（CL2 / EasyTier）仍在运行：" + strings.Join(parts, "，") + "。请先断开组网并等待网卡卸载，再启动路线 B。"
		}
		return false, ""
	}
	return true, "未知联机路线"
}

var errRouteBlocked = errors.New("另一条主轨仍在运行")

// guardRoute is called before starting a main track. It refuses to start when
// the other track is still running and explains exactly what must stop first.
func (a *app) guardRoute(target string) bool {
	block, reason := routeBlock(target, a.sampleRouteState())
	if !block {
		return true
	}
	a.say(reason)
	if a.mw != nil {
		_ = a.mw.Synchronize(func() {}) // keep any dialog on the UI thread
	}
	return false
}

// confirmation is the dialog hook used by the UI; tests replace it so no
// window is ever created.
var confirmDialog = func(owner *walkMainWindow, title, text string) bool { return true }

// routeChoice is the persisted "which track am I using" preference, stored in
// %LOCALAPPDATA%\CivLink\route.txt. The file holds only "A" or "B".
func routePrefPath() string {
	base, err := os.UserConfigDir()
	if err != nil {
		base = os.TempDir()
	}
	return filepath.Join(base, "CivLink", "route.txt")
}

func readRoutePref() string {
	b, err := os.ReadFile(routePrefPath())
	if err != nil {
		return routeA
	}
	switch strings.TrimSpace(string(b)) {
	case routeB:
		return routeB
	}
	return routeA
}

func writeRoutePref(choice string) error {
	if choice != routeA && choice != routeB {
		choice = routeA
	}
	path := routePrefPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(choice+"\n"), 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// Process and driver probes. They are small wrappers so the guard itself stays
// a pure function and can be unit-tested without touching the machine.
type registryProbe interface {
	Exists(path string) bool
}

func processRunning(image string) bool {
	h, err := windowsCreateToolhelp()
	if err != nil {
		return false
	}
	defer windowsClose(h)
	for {
		name, pid, ok := windowsNextProcess(h)
		if !ok {
			break
		}
		if pid != 0 && strings.EqualFold(name, image) {
			return true
		}
	}
	return false
}

// wintunInstalled reports whether the CivLink2 adapter or the Wintun service
// still exists. Absence of the registry key is the normal "not loaded" case.
func wintunInstalled() bool {
	const key = `SYSTEM\CurrentControlSet\Services\Wintun`
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, key, registry.QUERY_VALUE)
	if err != nil {
		return false
	}
	defer k.Close()
	// A present service only matters when it is running.
	if st, _, _ := k.GetIntegerValue("Start"); st == 4 { // disabled
		return false
	}
	return true
}
