package wan

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"golang.org/x/sys/windows"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

const core = "easytier-core.exe"
const cli = "easytier-cli.exe"

var hashes = map[string]string{
	"Packet.dll": "c7c03a87eac7243ccbe331554624b18803010b740e311fc8cfddb573096eacac",
	core:         "e0b4c1fdb1041e179235451ad6433d691e4b2978e87e8c762db48cb7baa747a9",
	cli:          "2fe5d84768fa6e9942715310306f6759fc108a8f7715a446ac9e75eb6d3ac611",
	"wintun.dll": "e5da8447dc2c320edc0fc52fa01885c103de8c118481f683643cacc3220dafce",
}

func Elevated() bool { return windows.GetCurrentProcessToken().IsElevated() }
func OpenWindow(parent uintptr) error {
	exe, e := os.Executable()
	if e != nil {
		return e
	}
	verb, _ := windows.UTF16PtrFromString("runas")
	file, e := windows.UTF16PtrFromString(exe)
	if e != nil {
		return e
	}
	arg, _ := windows.UTF16PtrFromString("--network")
	return windows.ShellExecute(windows.Handle(parent), verb, file, arg, nil, windows.SW_SHOWNORMAL)
}
func clearStage(dir string) {
	for name := range hashes {
		os.Remove(filepath.Join(dir, name))
	}
	os.Remove(dir)
}

// Copy only verified bytes into a fresh protected directory. Do not execute a
// user-supplied engine path, inherit ET_* configuration, or log credentials.
func stage(verifyOnly bool) (string, error) {
	source, e := cacheDir()
	if e != nil {
		return "", e
	}
	dir := ""
	if !verifyOnly {
		base, e := windows.KnownFolderPath(windows.FOLDERID_ProgramFiles, 0)
		if e != nil {
			return "", e
		}
		dir, e = os.MkdirTemp(base, "CivLink-session-")
		if e != nil {
			return "", e
		}
	}
	complete := false
	defer func() {
		if !complete && dir != "" {
			clearStage(dir)
		}
	}()
	for name, expected := range hashes {
		f, e := os.Open(filepath.Join(source, name))
		if e != nil {
			return "", fmt.Errorf("缺少 %s，请在普通窗口准备网络组件。", name)
		}
		b, e := io.ReadAll(io.LimitReader(f, 32<<20))
		f.Close()
		sum := sha256.Sum256(b)
		if e != nil || hex.EncodeToString(sum[:]) != expected {
			return "", fmt.Errorf("%s 校验失败，请重新解压原始运行包。", name)
		}
		if !verifyOnly {
			if e = os.WriteFile(filepath.Join(dir, name), b, 0600); e != nil {
				return "", e
			}
		}
	}
	complete = true
	return dir, nil
}
func command(ctx context.Context, dir, name string, args ...string) *exec.Cmd {
	c := exec.CommandContext(ctx, filepath.Join(dir, name), args...)
	c.Dir = dir
	c.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	c.Stdout = nil
	c.Stderr = nil
	// Never forward application tokens or untrusted network settings.
	c.Env = []string{"SystemRoot=" + os.Getenv("SystemRoot"), "WINDIR=" + os.Getenv("WINDIR"), "PATH=" + filepath.Join(os.Getenv("SystemRoot"), "System32"), "TEMP=" + dir, "TMP=" + dir, "USERPROFILE=" + dir, "APPDATA=" + dir, "LOCALAPPDATA=" + dir}
	return c
}
func CheckEngine() error {
	if _, e := stage(true); e != nil {
		return e
	}
	dir, e := cacheDir()
	if e != nil {
		return e
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	room := Room{Hub: netip.MustParseAddr("192.0.2.1"), secret: [32]byte{1}}
	args, _ := room.Args(1)
	f, e := os.CreateTemp("", "civlink-check-*.toml")
	if e != nil {
		return e
	}
	f.Close()
	defer os.Remove(f.Name())
	conf := command(ctx, dir, core, append(args, "--check-config", "--config-file", f.Name())...)
	conf.Env = append(conf.Env, room.CredentialEnv())
	if e = conf.Run(); e != nil {
		return errors.New("网络组件未通过参数检查")
	}
	for _, name := range []string{core, cli} {
		v, e := command(ctx, dir, name, "--version").Output()
		if e != nil || !strings.Contains(string(v), "2.7.2") {
			return errors.New("网络组件版本不匹配")
		}
	}
	return nil
}
func checkLocal() error {
	if _, err := net.InterfaceByName(Device); err == nil {
		return errors.New("已有 CivLink2 网卡，请先断开原有会话。")
	}
	list, e := net.InterfaceAddrs()
	if e != nil {
		return e
	}
	subnet := netip.MustParsePrefix("10.216.73.0/24")
	for _, a := range list {
		if p, e := netip.ParsePrefix(a.String()); e == nil && p.Overlaps(subnet) {
			return errors.New("当前网络与 10.216.73.0/24 有重叠，已停止，避免路由冲突。")
		}
	}
	return nil
}
func freeRPC() (string, error) {
	l, e := net.Listen("tcp4", "127.0.0.1:0")
	if e != nil {
		return "", errors.New("无法分配本机管理端口。")
	}
	defer l.Close()
	return l.Addr().String(), nil
}
func windowsArgs(r Room, seat int, rpc string) ([]string, error) {
	return windowsArgsProfile(r, seat, rpc, P2PProfile{})
}
func windowsArgsProfile(r Room, seat int, rpc string, p P2PProfile) ([]string, error) {
	args, e := r.ArgsWithProfile(seat, p)
	if e != nil {
		return nil, e
	}
	for i, s := range args {
		if s == RPC {
			args[i] = rpc
			return args, nil
		}
	}
	return nil, errors.New("本机管理地址未配置。")
}
func linkUp(seat int) bool {
	list, e := net.Interfaces()
	if e != nil {
		return false
	}
	for _, iface := range list {
		if iface.Flags&net.FlagUp == 0 || !strings.HasPrefix(strings.ToLower(iface.Name), "civlink2") {
			continue
		}
		addrs, _ := iface.Addrs()
		for _, a := range addrs {
			if a.String() == IP(seat)+"/24" {
				return true
			}
		}
	}
	return false
}
func jobFor(p *os.Process) (windows.Handle, error) {
	j, e := windows.CreateJobObject(nil, nil)
	if e != nil {
		return 0, e
	}
	var spec windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	spec.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	_, e = windows.SetInformationJobObject(j, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&spec)), uint32(unsafe.Sizeof(spec)))
	if e == nil {
		var h windows.Handle
		h, e = windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(p.Pid))
		if e == nil {
			e = windows.AssignProcessToJobObject(j, h)
			windows.CloseHandle(h)
		}
	}
	if e != nil {
		windows.CloseHandle(j)
		return 0, e
	}
	return j, nil
}
func Connect(parent context.Context, room Room, seat int, update func(string)) error {
	return ConnectProfile(parent, room, seat, P2PProfile{}, update)
}

// ConnectProfile is Connect with the experimental P2P switch. A zero profile
// is the shipped pure QUIC relay connection.
func ConnectProfile(parent context.Context, room Room, seat int, p P2PProfile, update func(string)) error {
	if !Elevated() {
		return errors.New("创建虚拟网卡需要 Windows 管理员权限。")
	}
	if e := checkLocal(); e != nil {
		return e
	}
	rpc, e := freeRPC()
	if e != nil {
		return e
	}
	args, e := windowsArgsProfile(room, seat, rpc, p)
	if e != nil {
		return e
	}
	ctx, cancel := context.WithDeadline(parent, room.Expires)
	defer cancel()
	dir, e := stage(false)
	if e != nil {
		return e
	}
	defer clearStage(dir)
	c := command(ctx, dir, core, args...)
	c.Env = append(c.Env, room.CredentialEnv())
	if e = c.Start(); e != nil {
		return errors.New("网络组件启动失败，请核对运行包和系统权限。")
	}
	job, e := jobFor(c.Process)
	if e != nil {
		c.Process.Kill()
		c.Wait()
		return errors.New("无法管理网络进程，已停止。")
	}
	defer windows.CloseHandle(job)
	done := make(chan struct{})
	go func() { _ = c.Wait(); close(done) }()
	defer func() { cancel(); <-done }()
	start := time.Now()
	missingSince := start
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	expand := p.EnableP2P || p.EnableSymPunch || p.EnableIPv6 || len(p.StunServers) > 0
	var fallback *exec.Cmd
	var fallbackDone chan struct{}
	fallbackDecided := false
	for {
		select {
		case <-ctx.Done():
			if fallback != nil {
				_ = fallback.Process.Kill()
				<-fallbackDone
			}
			if parent.Err() != nil {
				return nil
			}
			return errors.New("邀请码已过期，连接已结束。")
		case <-done:
			if parent.Err() != nil {
				return nil
			}
			if !room.Expires.After(time.Now()) {
				return errors.New("邀请码已过期，连接已结束。")
			}
			return errors.New("网络组件已退出，请检查是否有同名网卡或驱动权限问题。")
		case <-tick.C:
			if fallback != nil {
				select {
				case <-fallbackDone:
					if parent.Err() != nil {
						return nil
					}
					return errors.New("回退后的网络组件已退出，请检查是否有同名网卡或驱动权限问题。")
				default:
				}
			}
			ready := linkUp(seat)
			expired := adapterExpired(&missingSince, time.Now(), ready)
			if !ready {
				update("等待虚拟网卡就绪…")
				if expired {
					return errors.New("虚拟网卡未就绪，请检查驱动和系统权限。")
				}
				continue
			}
			query, stop := context.WithTimeout(ctx, 1500*time.Millisecond)
			data, err := command(query, dir, cli, "-p", rpc, "-o", "json", "peer").Output()
			stop()
			status, parseErr := Status(data, seat)
			if err != nil || parseErr != nil || !status.Online {
				if status.Conflict {
					return errors.New("座位冲突，请与好友核对后重新加入。")
				}
				if time.Since(start) > 25*time.Second {
					update("尚未收到节点确认，正在重连。请核对邀请码是否已撤销，或检查 UDP 网络。")
				} else {
					update("网卡已就绪，等待节点确认…")
				}
				continue
			}
			if expand && !fallbackDecided && fallback == nil && status.DirectPeers() == 0 && time.Since(start) >= 30*time.Second {
				// Experimental P2P is on but no peer has a direct path after
				// the grace window: restart the engine with the pure QUIC relay
				// baseline once so the room keeps working.
				fallbackDecided = true
				if args, e2 := windowsArgsProfile(room, seat, rpc, P2PProfile{}); e2 == nil {
					c2 := command(ctx, dir, core, args...)
					c2.Env = append(c2.Env, room.CredentialEnv())
					if e3 := c2.Start(); e3 == nil {
						fallback = c2
						fallbackDone = make(chan struct{})
						go func(cmd *exec.Cmd, done chan struct{}) { _ = cmd.Wait(); close(done) }(c2, fallbackDone)
						update("P2P 直连未建立，已回退到纯中继基线…")
					}
				}
			}
			if fallback != nil {
				update("已回退到纯中继基线（P2P 未建立）。\r\n" + status.Text(seat))
			} else {
				update(status.Text(seat))
			}
		}
	}
}
