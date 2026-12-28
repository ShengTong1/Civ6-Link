package main

import (
	"civlink/core/sim"
	"civlink/core/wan"
	"civlink/ui"
	"context"
	"flag"
	"fmt"
	"github.com/lxn/walk"
	"os"
	"runtime"
	"time"
)

func main() {
	runtime.LockOSThread()
	test := flag.Bool("selftest", false, "运行本机 UDP 和覆盖网自测并退出")
	demo := flag.Bool("demo", false, "以示例数据打开玩家页")
	smoke := flag.Bool("smoke", false, "隐藏窗口并自测桌面控件")
	network := flag.Bool("network", false, "独立组网窗口")
	checkEngine := flag.Bool("check-engine", false, "校验组网组件与配置")
	prepare := flag.Bool("prepare-network", false, "获取并校验网络组件")
	checkRoom := flag.Bool("check-room", false, "在节点管理端取回邀请并校验，输出不含邀请码")
	flag.Parse()
	if *checkRoom {
		r, e := wan.Manage(context.Background(), false)
		if e != nil {
			fmt.Fprintln(os.Stderr, e)
			os.Exit(1)
		}
		if _, e = wan.Parse(r.Code(), time.Now()); e != nil {
			os.Exit(1)
		}
		fmt.Println("PASS: cloud invite")
		return
	}
	if *prepare {
		if e := wan.Prepare(context.Background()); e != nil {
			fmt.Fprintln(os.Stderr, e)
			os.Exit(1)
		}
		*checkEngine = true
	}
	if *checkEngine {
		if e := wan.CheckEngine(); e != nil {
			fmt.Fprintln(os.Stderr, e)
			os.Exit(1)
		}
		fmt.Println("PASS: EasyTier 2.7.2, Wintun hashes and configuration")
		return
	}
	if *network {
		if e := ui.RunNetwork(*smoke); e != nil {
			if *smoke {
				fmt.Fprintln(os.Stderr, e)
			} else {
				walk.MsgBox(nil, "CivLink", e.Error(), walk.MsgBoxIconError)
			}
			os.Exit(1)
		}
		return
	}
	if *test {
		r, e := sim.FullSuite(context.Background())
		fmt.Print(r)
		if e != nil {
			fmt.Fprintln(os.Stderr, e)
			os.Exit(1)
		}
		return
	}
	if e := ui.Run(*demo, *smoke); e != nil {
		if *smoke {
			fmt.Fprintln(os.Stderr, e)
		} else {
			walk.MsgBox(nil, "CivLink", e.Error(), walk.MsgBoxIconError)
		}
		os.Exit(1)
	}
}
