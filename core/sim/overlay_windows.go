package sim

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// Set by package.ps1 to bind this build to its network-only test binary.
var overlaySHA string

func overlayReport(out []byte) (string, error) {
	out = bytes.TrimSpace(out)
	line := string(out[bytes.LastIndexByte(out, '\n')+1:])
	var sets, checks, fails, frames, ab, ba, fastAB, fastBA int
	const format = "CL-OVERLAY-1 %d %d %d %d %d %d %d %d"
	n, err := fmt.Sscanf(line, format, &sets, &checks, &fails, &frames, &ab, &ba, &fastAB, &fastBA)
	if err != nil || n != 8 || fmt.Sprintf(format, sets, checks, fails, frames, ab, ba, fastAB, fastBA) != line || sets != 9 || checks < 1456 || fails != 0 || frames < 56 ||
		ab < 40 || ba < 40 || fastAB <= ab || fastBA <= ba || fastAB > 60 || fastBA > 60 {
		return "", errors.New("覆盖网自测结果不完整或未通过")
	}
	return fmt.Sprintf("ICV6 v0.4.1 覆盖网  ·  %d 组，%d 项检查通过\r\n"+
		"8 端回环  ·  %d 个 UDP 包，56 个方向逐一核验，离开与重入通过\r\n"+
		"协议模拟  ·  房主中继、直连恢复、广播分发、双栈和 NAT 变更通过\r\n"+
		"模拟直连中断  ·  默认双向收到 %d/60、%d/60，实验参数 %d/60、%d/60\r\n"+
		"实验参数只用于对照，不改变 CL2 联机线路。\r\n", sets, checks, frames, ab, ba, fastAB, fastBA), nil
}

func overlay(ctx context.Context) (string, error) {
	exe, err := os.Executable()
	if err != nil || len(overlaySHA) != 64 {
		return "", errors.New("此开发构建未绑定覆盖网自测组件，请使用完整发行包")
	}
	path := filepath.Join(filepath.Dir(exe), "CivLink-OverlayTest.exe")
	f, err := os.Open(path)
	if err != nil {
		return "", errors.New("缺少覆盖网自测组件，请完整解压发行包")
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > 32<<20 {
		return "", errors.New("覆盖网自测组件文件异常")
	}
	h := sha256.New()
	if _, err = io.Copy(h, io.LimitReader(f, 32<<20)); err != nil || !strings.EqualFold(fmt.Sprintf("%x", h.Sum(nil)), overlaySHA) {
		return "", errors.New("覆盖网自测组件校验失败，请重新解压同版本发行包")
	}
	child, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(child, path)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	out, err := cmd.Output()
	if err != nil {
		return "", errors.New("覆盖网检查未完成，请检查本机 UDP 回环和发行包完整性")
	}
	return overlayReport(out)
}

func FullSuite(ctx context.Context) (string, error) {
	base, err := Suite()
	if err != nil {
		return base, err
	}
	report, err := overlay(ctx)
	return base + "\r\n" + report, err
}
