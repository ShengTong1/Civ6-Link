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
	demo := flag.Bool("demo", false, "以示例数据打开玩家页")
	smoke := flag.Bool("smoke", false, "隐藏窗口并自测桌面控件")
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
	if e := ui.Run(*demo, *smoke); e != nil {
		if *smoke {
			fmt.Fprintln(os.Stderr, e)
		} else {
			walk.MsgBox(nil, "CivLink", e.Error(), walk.MsgBoxIconError)
		}
		os.Exit(1)
	}
}
