package wan

import (
	"context"
	"encoding/json"
	"errors"
	"golang.org/x/sys/windows"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
)

// Operator capability is SSH key authentication, never a key shipped inside the app.
type Owner struct {
	Alias string
	IP    string
}

func Operator() (Owner, bool) {
	var op Owner
	base, e := os.UserCacheDir()
	if e != nil {
		return op, false
	}
	b, e := os.ReadFile(filepath.Join(base, "CivLink", "hub.json"))
	if e != nil || len(b) > 1024 || json.Unmarshal(b, &op) != nil {
		return op, false
	}
	return op, regexp.MustCompile("^[A-Za-z0-9][A-Za-z0-9._-]{0,79}$").MatchString(op.Alias)
}
func Manage(parent context.Context, closeRoom bool) (Room, error) {
	op, ok := Operator()
	if !ok {
		return Room{}, errors.New("本机没有节点管理配置，请使用房主发来的邀请码。")
	}
	system, e := windows.GetSystemDirectory()
	if e != nil {
		return Room{}, e
	}
	ctx, cancel := context.WithTimeout(parent, 22*time.Second)
	defer cancel()
	action := "/usr/local/lib/civlink-hub/room invite"
	if closeRoom {
		action = "/usr/local/lib/civlink-hub/room close"
	}
	c := exec.CommandContext(ctx, filepath.Join(system, "OpenSSH", "ssh.exe"), "-T", "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=yes", "-o", "ConnectTimeout=9", "-o", "ClearAllForwardings=yes", "-o", "ForwardAgent=no", op.Alias, action)
	c.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	out, e := c.Output()
	if e != nil {
		return Room{}, errors.New("未能连接管理节点，请检查本机 OpenSSH 配置及节点状态。")
	}
	if closeRoom {
		if strings.TrimSpace(string(out)) != "CLOSED" {
			return Room{}, errors.New("未确认关闭，请核对节点状态。")
		}
		return Room{}, nil
	}
	return FromHub(op.IP, out, time.Now())
}
