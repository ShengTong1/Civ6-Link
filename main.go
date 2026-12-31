package main

import (
	"civlink/core/sim"
	"civlink/ui"
	"context"
	"flag"
	"fmt"
	"github.com/lxn/walk"
	"os"
	"runtime"
)

func main() {
	runtime.LockOSThread()
	test := flag.Bool("selftest", false, "运行本机 UDP 和覆盖网自测并退出")
	flag.Bool("demo", false, "兼容旧版启动参数")
	smoke := flag.Bool("smoke", false, "隐藏窗口并自测桌面控件")
	page := flag.Int("page", -1, "启动页 0 房主，1 客机，2 状态，3 工具，4 关于")
	flag.Parse()
	if *test {
		r, e := sim.FullSuite(context.Background())
		fmt.Print(r)
		if e != nil {
			fmt.Fprintln(os.Stderr, e)
			os.Exit(1)
		}
		return
	}
	if e := ui.RunPage(*smoke, *page); e != nil {
		if *smoke {
			fmt.Fprintln(os.Stderr, e)
		} else {
			walk.MsgBox(nil, "CivLink", e.Error(), walk.MsgBoxIconError)
		}
		os.Exit(1)
	}
	if *smoke {
		fmt.Println("CivLink desktop smoke passed")
	}
}
