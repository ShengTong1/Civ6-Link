package netx

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sort"
	"sync"
	"time"
)

const (
	None = iota
	Partial
	Helper
	Waiting
	Lobby
)

type Result struct {
	Addr            netip.Addr
	Game, Discovery PortProbe
}

func success(p PortProbe) bool {
	return p.Outcome == ProbeOK && p.Resp != nil && (p.Resp.ResponderKind == ResponderDLL || p.Resp.ResponderKind == ResponderGUI)
}
func (r Result) Grade() int {
	a, b := r.Game, r.Discovery
	if !success(a) && !success(b) {
		return None
	}
	if !success(a) || !success(b) {
		return Partial
	}
	if a.Resp.ResponderKind != ResponderDLL || b.Resp.ResponderKind != ResponderDLL {
		return Helper
	}
	if !a.Resp.LobbyActive || !b.Resp.LobbyActive {
		return Waiting
	}
	return Lobby
}
func (r Result) Summary() string {
	if r.Game.Outcome == ProbeWrongAdapter && r.Discovery.Outcome == ProbeWrongAdapter {
		return "虚拟网卡与目标地址不匹配，请检查选路"
	}
	return [...]string{"两项均未确认，请核对房主地址和应答状态", "部分可达，请分别查看下方结果", "两个端口均有回应，助手在线，尚未确认游戏房间", "游戏组件在线，未确认已开房", "房主报告已开房，请在游戏局域网列表核实"}[r.Grade()]
}
func (r Result) Family() string {
	if r.Addr.Is4() {
		return "IPv4"
	}
	return "IPv6"
}
func Describe(p PortProbe) string {
	if success(p) {
		kind := "游戏组件"
		if p.Resp.ResponderKind == ResponderGUI {
			kind = "助手"
		}
		return fmt.Sprintf("%s应答  %.1f ms", kind, float64(p.RTT)/float64(time.Millisecond))
	}
	switch p.Outcome {
	case ProbeTimeout:
		return "未收到回应"
	case ProbeConnReset:
		return "端口未监听"
	case ProbeWrongAdapter:
		return "未选中对应的虚拟网卡，已停止发送。请确认双方已加入同一个虚拟网络"
	case ProbeNoRoute:
		return "无可用路由"
	default:
		return "未能确认"
	}
}
func (r Result) Details() string {
	return fmt.Sprintf("%s   %s\r\n  房间发现  ·  %s\r\n  对局通信  ·  %s", r.Family(), r.Summary(), Describe(r.Discovery), Describe(r.Game))
}

// A share code contains only one address. Only a hostname can supply both.
func candidates(ips []netip.Addr) []netip.Addr {
	var out []netip.Addr
	seen := map[bool]bool{}
	for _, a := range ips {
		a = a.Unmap()
		if _, _, err := ClassifyIP(a); err != nil || seen[a.Is4()] || !a.IsGlobalUnicast() {
			continue
		}
		out = append(out, a)
		seen[a.Is4()] = true
	}
	return out
}

func Check(ctx context.Context, raw string) ([]Result, error) {
	input, err := ParseHostInput(raw)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var ips []netip.Addr
	if input.Kind == KindDomain {
		resCtx, stop := context.WithTimeout(ctx, 2*time.Second)
		defer stop()
		ips, err = net.DefaultResolver.LookupNetIP(resCtx, "ip", input.Host)
		if err != nil {
			return nil, errors.New("房主域名解析失败，请核对域名或使用分享码")
		}
	} else {
		ip, err := netip.ParseAddr(input.Host)
		if err != nil {
			return nil, err
		}
		ips = []netip.Addr{ip}
	}
	ips = candidates(ips)
	if len(ips) == 0 {
		return nil, errors.New("未找到可用的房主地址")
	}
	out := measure(ctx, ips, probeOnePortGo)
	return out, ctx.Err()
}

type probeFunc func(context.Context, netip.Addr, int, time.Duration) PortProbe

func measure(ctx context.Context, ips []netip.Addr, probe probeFunc) []Result {
	out := make([]Result, len(ips))
	var wg sync.WaitGroup
	for i, ip := range ips {
		r := &out[i]
		r.Addr = ip
		wg.Add(2)
		for port, dest := range map[int]*PortProbe{GamePort: &r.Game, LobbyPortFirst: &r.Discovery} {
			go func(ip netip.Addr, p int, d *PortProbe) {
				defer wg.Done()
				*d = probe(ctx, ip, p, 2500*time.Millisecond)
			}(ip, port, dest)
		}
	}
	wg.Wait()
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Grade() != b.Grade() {
			return a.Grade() > b.Grade()
		}
		return max(a.Game.RTT, a.Discovery.RTT) < max(b.Game.RTT, b.Discovery.RTT)
	})
	return out
}
