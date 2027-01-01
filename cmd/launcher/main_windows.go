package main

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"civlink/cmd/launcher/internal/portable"
	"github.com/lxn/win"
)

func main() {
	if err := launch(); err != nil {
		text, _ := syscall.UTF16PtrFromString(err.Error())
		title, _ := syscall.UTF16PtrFromString("CivLink 启动失败")
		win.MessageBox(0, text, title, win.MB_OK|win.MB_ICONERROR)
		os.Exit(1)
	}
}

func launch() error {
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("无法定位启动器：%w", err)
	}
	cmd, err := portable.Command(filepath.Dir(exe), os.Args[1:])
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("请完整解压到同一目录，确认 CivLink.exe 存在且允许运行。\n%w", err)
	}
	return cmd.Process.Release()
}
