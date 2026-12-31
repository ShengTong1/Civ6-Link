package ui

import (
	"civlink/core/inject"
	"civlink/core/ipc"
	"civlink/core/netx"
	"context"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/lxn/walk"
	. "github.com/lxn/walk/declarative"
	"golang.org/x/sys/windows"
)

func describeSession(s *ipc.Snapshot) string {
	var b strings.Builder
	patch, _, _ := s.PatchSummary()
	fmt.Fprintf(&b, "%s · %s · 配置 #%d · 重载 %d 次\r\n%s\r\n游戏 %d · 发现 %d · 发送 %d · 收到 %d · 丢弃 %d\r\n", s.VersionString(), s.DllStateText(), s.ConfigSeq, s.ConfigReloadCount, patch, s.GamePort, s.LobbyPort, s.TxPackets, s.RxPackets, s.Dropped)
	fmt.Fprintf(&b, "本机 %s · 房主 %s · 中继 %d · 直连 %d · 广播 %d\r\n", s.LocalVIP, s.HostVIP, s.Relayed, s.Direct, s.Fanout)
	for _, p := range s.Peers {
		role := "客机"
		if p.IsHost {
			role = "房主"
		}
		state := map[int]string{ipc.PeerConnected: "已连接", ipc.PeerConnecting: "连接中", ipc.PeerTimeout: "超时"}[p.State]
		fmt.Fprintf(&b, "%s → %s %s %s %s %s %d ms 发/收 %d/%d\r\n", s.LocalVIP, role, p.VIP, p.RealAddr, p.LinkText(), state, p.RTT, p.TxPackets, p.RxPackets)
	}
	if s.LastError != "" {
		fmt.Fprintln(&b, s.LastError)
	}
	return b.String() + "\r\n" + strings.Join(s.Log, "\r\n")
}

func (a *app) tools() {
	if a.busy || a.armed {
		a.feedback.SetText("请先完成操作或取消等待。")
		return
	}
	if err := a.toolsDialog(true); err != nil {
		a.feedback.SetText(err.Error())
	}
}

func (a *app) toolsDialog(interactive bool) error {
	var dlg *walk.Dialog
	var output *walk.TextEdit
	var code *walk.LineEdit
	var responder netx.Responder
	var expiry *time.Timer
	defer func() {
		if expiry != nil {
			expiry.Stop()
		}
	}()
	defer responder.Stop()
	ctx, cancel := context.WithCancel(a.ctx)
	defer cancel()
	show := func(text string) { output.SetText(text) }
	refresh := func() {
		if a.busy || !interactive {
			show("等待游戏组件就绪。")
			return
		}
		var pid uint32
		if a.session != nil && a.session.process != 0 {
			pid = a.session.game.PID
		} else {
			game, err := inject.FindGame()
			if err != nil {
				show(err.Error())
				return
			}
			pid = game.PID
		}
		var reader ipc.StateReader
		defer reader.Close()
		snap, err := reader.Read(pid)
		if err != nil {
			show(err.Error())
			return
		}
		show(describeSession(snap))
	}
	copyText := func(value string) {
		if err := walk.Clipboard().SetText(value); err != nil {
			show(err.Error())
		} else {
			show("已复制到剪贴板。")
		}
	}
	share := func() {
		if a.idle() {
			a.refreshNICOptions()
			a.refreshIPv6NICOptions()
		}
		ip, err := netip.ParseAddr(a.shareAddress(a.usingIPv6()))
		if err != nil {
			show("未找到可分享的地址")
			return
		}
		text, err := netx.EncodeShareCode(ip)
		if err != nil {
			show(err.Error())
			return
		}
		copyText(text)
	}
	open := func(file string) func() {
		return func() {
			game, err := inject.FindGame()
			if err != nil {
				show(err.Error())
				return
			}
			dir := filepath.Dir(game.Exe)
			path := filepath.Join(dir, file)
			if _, err = os.Stat(path); err != nil {
				show(err.Error())
				return
			}
			var args *uint16
			if file != "" {
				system, err := windows.GetSystemDirectory()
				if err != nil {
					show(err.Error())
					return
				}
				args = windows.StringToUTF16Ptr(windows.EscapeArg(path))
				path = filepath.Join(system, "notepad.exe")
			}
			if err = windows.ShellExecute(0, windows.StringToUTF16Ptr("open"), windows.StringToUTF16Ptr(path), args, nil, windows.SW_SHOWNORMAL); err != nil {
				show(err.Error())
			}
		}
	}
	running := false
	run := func(fn func() string) {
		if running {
			return
		}
		running = true
		show("检测中…")
		go func() {
			text := fn()
			a.post(func() {
				running = false
				if ctx.Err() == nil && !dlg.IsDisposed() {
					show(text)
				}
			})
		}()
	}
	check := func() {
		sel, err := a.requestNIC(nicConfigPath())
		if err != nil || !sel.IsAuto() {
			show("该工具使用系统路由，请在自动选择网卡时测通。")
			return
		}
		if a.host() {
			if responder.Running() {
				expiry.Stop()
				responder.Stop()
				show(fmt.Sprintf("已停止，共应答 %d 次。", responder.Hits.Load()))
				return
			}
			if !a.idle() {
				show("请先停止联机。")
				return
			}
			responder.Hits.Store(0)
			listening, failed, err := responder.Start()
			if err != nil {
				show(err.Error())
				return
			}
			show("临时应答已开启，关闭工具窗口或 120 秒后停止。\r\n监听 " + strings.Join(listening, "  ") + "\r\n" + strings.Join(failed, "\r\n"))
			expiry = time.AfterFunc(120*time.Second, func() {
				a.post(func() {
					if ctx.Err() == nil && responder.Running() {
						responder.Stop()
						show("临时应答已到期。")
					}
				})
			})
			return
		}
		input := a.controls().code.Text()
		if a.usingIPv6() {
			if _, err := parseIPv6HostInput(input); err != nil {
				show(err.Error())
				return
			}
		} else if a.lanSearch.Checked() {
			show("请取消自动搜索并填写房主地址。")
			return
		}
		run(func() string {
			results, err := netx.Check(ctx, input)
			if err != nil {
				return err.Error()
			}
			var lines []string
			for _, r := range results {
				lines = append(lines, r.Details())
			}
			return strings.Join(lines, "\r\n")
		})
	}
	diag := func() {
		run(func() string {
			r := netx.RunDiagnosis(ctx, 5*time.Second)
			return fmt.Sprintf("系统路由检测 · 网卡 %d\r\nIPv4 %t %s · NAT %t\r\nIPv6 %t %s · DNS AAAA %t\r\n%s", len(r.Adapters), r.IPv4.OK, r.IPv4.Public, r.IPv4NAT, r.IPv6.OK, r.IPv6.Public, r.DNSv6, strings.Join(r.LocalV6, "\r\n"))
		})
	}
	label := "测试房主连接"
	if a.host() {
		label = "开关临时应答"
	}
	d := Dialog{AssignTo: &dlg, Title: "状态与工具", Layout: VBox{}, Size: Size{Width: 550, Height: 410}, Children: []Widget{
		bar(PushButton{Text: "刷新状态与日志", OnClicked: refresh}, PushButton{Text: "复制结果", OnClicked: func() { copyText(output.Text()) }}, PushButton{Text: "网络检测", ToolTipText: "使用系统路由查询公网出口", OnClicked: diag}, HSpacer{}),
		bar(PushButton{Text: "游戏目录", OnClicked: open("")}, PushButton{Text: "打开日志", OnClicked: open("injciv6-log.txt")}, PushButton{Text: "打开配置", Visible: !a.usingCloud(), OnClicked: open(inject.ConfigFile)}, HSpacer{}),
		bar(PushButton{Text: label, Visible: !a.usingCloud(), OnClicked: check}, PushButton{Text: "复制地址码", Visible: !a.usingCloud() && a.host(), OnClicked: share}, LineEdit{AssignTo: &code, CueBanner: "错误码", MaxLength: 10}, PushButton{Text: "查错误码", OnClicked: func() {
			n, err := strconv.Atoi(code.Text())
			if err != nil {
				show("请输入数字")
				return
			}
			show(netx.TranslateCode(n))
		}}),
		TextEdit{AssignTo: &output, ReadOnly: true, VScroll: true, StretchFactor: 1}, note("日志和配置可能包含私人信息，分享前请脱敏。"),
	}}
	if err := d.Create(a.mw); err != nil {
		return err
	}
	defer dlg.Dispose()
	refresh()
	if interactive {
		dlg.Run()
	}
	return nil
}
