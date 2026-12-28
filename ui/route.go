package ui

import (
	"civlink/core/inject"
	"civlink/core/ipc"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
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
// field is produced by a live probe in production and injected in tests.
type routeState struct {
	EasyTierRunning bool // easytier-core.exe (CL2 engine) running
	WintunInstalled bool // Wintun driver present / CivLink2 adapter still around
	Injected        bool // hookdll64.dll loaded in the game process
}

// routeBlock decides whether starting the target route is allowed. It returns
// a user-facing reason naming exactly what must stop first.
func routeBlock(target string, s routeState) (bool, string) {
	switch target {
	case routeA:
		if s.Injected {
			return true, "路线 B（injciv6 注入）仍在游戏中运行：hookdll64.dll 尚未卸载。请先在「开始联机」点「移除注入」，确认显示未注入后再连接路线 A。"
		}
	case routeB:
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
	default:
		return true, "未知联机路线"
	}
	return false, ""
}

// routeBlock stays a pure function so it can be unit-tested on a clean machine.
// Live sampling is the only impure part.

// injectionLoaded reports whether hookdll64.dll is currently loaded in the
// game process. known=false means there is no game process to ask.
func (a *app) injectionLoaded() (loaded, known bool) {
	pid, err := ipc.GamePID()
	if err != nil || pid == 0 {
		return false, false
	}
	if snap, err := a.reader.Read(pid); err == nil && snap.PID == pid && snap.Alive {
		switch snap.DllState {
		case ipc.DllReady, ipc.DllHostActive, ipc.DllClientActive, ipc.DllUnloading:
			return true, true
		}
		return false, true
	}
	tool, err := a.injectTool()
	if err != nil || tool.VerifyChecksums() != nil {
		return false, true
	}
	loaded, err = inject.Status(a.ctx, tool, pid)
	if err != nil {
		return false, true
	}
	return loaded, true
}

// sampleRouteState reads the real machine state for the guard.
func (a *app) sampleRouteState() routeState {
	s := routeState{EasyTierRunning: processRunning("easytier-core.exe"), WintunInstalled: wintunInstalled()}
	s.Injected, _ = a.injectionLoaded()
	return s
}

// guardRoute is called before a main track starts. It refuses when the other
// track is still running and explains what must stop first. Tests replace
// a.sample so no process is touched.
func (a *app) guardRoute(target string) bool {
	blocked, reason := a.guardCheck(target)
	if blocked {
		a.say(reason)
		return false
	}
	return true
}

// guardCheck returns the guard decision without speaking, so callers can
// combine the reason into their own error message.
func (a *app) guardCheck(target string) (bool, string) {
	if target == routeA {
		if a.play.injecting {
			return true, "请等待路线 B 的注入操作完成后再启动路线 A。"
		}
		if a.play.bridgeSession != nil {
			return true, "路线 B 的 Bridge 会话尚未清理，请先点击「移除注入」。"
		}
	}
	sample := a.sample
	if sample == nil {
		sample = a.sampleRouteState
	}
	return routeBlock(target, sample())
}

// routePrefPath returns %LOCALAPPDATA%\CivLink\route.txt. Tests override it.
var routePrefPathVar string

func routePrefPath() string {
	if routePrefPathVar != "" {
		return routePrefPathVar
	}
	base, err := os.UserConfigDir()
	if err != nil {
		base = os.TempDir()
	}
	return filepath.Join(base, "CivLink", "route.txt")
}

func readRoutePref() string {
	b, err := os.ReadFile(routePrefPath())
	if err == nil && strings.TrimSpace(string(b)) == routeB {
		return routeB
	}
	return routeA
}

func writeRoutePref(choice string) error {
	if choice != routeB {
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

// processRunning checks the process list for an image name (case-insensitive).
func processRunning(image string) bool {
	h, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	var ent windows.ProcessEntry32
	ent.Size = uint32(unsafe.Sizeof(ent))
	for err = windows.Process32First(h, &ent); err == nil; err = windows.Process32Next(h, &ent) {
		if strings.EqualFold(windows.UTF16ToString(ent.ExeFile[:]), image) {
			return true
		}
	}
	return false
}

// wintunInstalled reports whether a Wintun service is installed and not
// disabled. A missing key is the normal "no driver loaded" case.
func wintunInstalled() bool {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Services\Wintun`, registry.QUERY_VALUE)
	if err != nil {
		return false
	}
	defer k.Close()
	if st, _, err := k.GetIntegerValue("Start"); err == nil && st == 4 {
		return false
	}
	return true
}

var _ = fmt.Sprintf
