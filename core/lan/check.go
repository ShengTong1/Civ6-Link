package lan

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

const port = 46286
const Lifetime = 120 * time.Second
const rounds = 20
const contactSize = 80
const broadcasts = 3

// Only fixed-size challenge frames are supported. No game content is read or forwarded.
func sign(key [16]byte, b []byte) []byte {
	mac := hmac.New(sha256.New, key[:])
	mac.Write(b)
	return mac.Sum(nil)
}
func request(key [16]byte, size int, group bool) []byte {
	p := make([]byte, size)
	copy(p, "CLN1")
	if group {
		p[4] = 1
	}
	if _, e := rand.Read(p[5:21]); e != nil {
		return nil
	}
	copy(p[size-32:], sign(key, p[:size-32]))
	return p
}
func valid(key [16]byte, p []byte, reply bool) bool {
	switch len(p) {
	case contactSize, 96, 512, 1104, 1280:
	default:
		return false
	}
	if !bytes.Equal(p[:4], []byte("CLN1")) || p[4] > 3 || ((p[4]&2) != 0) != reply || p[4]&1 != 0 && len(p) != 96 {
		return false
	}
	n := len(p) - 32
	return hmac.Equal(p[n:], sign(key, p[:n]))
}
func response(key [16]byte, p []byte) []byte {
	q := bytes.Clone(p)
	q[4] |= 2
	n := len(q) - 32
	copy(q[n:], sign(key, q[:n]))
	return q
}

type Host struct {
	Code          string
	Until         time.Time
	Direct, Group atomic.Int64
	conn          *net.UDPConn
	once          sync.Once
	done          chan struct{}
}

func Start(n Network) (*Host, error) {
	list, e := Networks()
	if e != nil {
		return nil, e
	}
	if !slices.Contains(list, n) {
		return nil, errors.New("网卡状态已变化，请刷新后再试")
	}
	i, e := newInvite(n)
	if e != nil {
		return nil, e
	}
	c, e := net.ListenUDP("udp4", &net.UDPAddr{Port: port})
	if e != nil {
		return nil, errors.New("无法开启 UDP 46286，请确认没有其他测试正在运行")
	}
	h := &Host{Code: i.code(), Until: time.Now().Add(Lifetime), conn: c, done: make(chan struct{})}
	if e = c.SetReadDeadline(h.Until); e != nil {
		c.Close()
		return nil, e
	}
	go h.serve(i)
	return h, nil
}
func (h *Host) Done() <-chan struct{} { return h.done }
func (h *Host) Close()                { h.once.Do(func() { h.conn.Close(); close(h.done) }) }
func (h *Host) serve(i invite) {
	defer h.Close()
	var buf [2048]byte
	seen := make(map[[16]byte]bool)
	for time.Now().Before(h.Until) {
		n, from, e := h.conn.ReadFromUDPAddrPort(buf[:])
		if e != nil {
			if errors.Is(e, net.ErrClosed) || !time.Now().Before(h.Until) {
				return
			}
			var ne net.Error
			if errors.As(e, &ne) && ne.Timeout() {
				return
			}
			continue
		}
		ip := from.Addr()
		if !i.peer.Contains(ip) || ip == i.peer.Addr() || ip == broadcast(i.peer) || ip == i.peer.Masked().Addr() || from.Port() == 0 {
			continue
		}
		p := buf[:n]
		if !valid(i.key, p, false) {
			continue
		}
		nonce := [16]byte(p[5:21])
		if seen[nonce] {
			continue
		}
		if len(seen) >= 1024 {
			return
		}
		seen[nonce] = true
		if _, e = h.conn.WriteToUDPAddrPort(response(i.key, p), from); e != nil {
			continue
		}
		if n == contactSize {
			continue
		}
		if p[4] == 1 {
			h.Group.Add(1)
		} else {
			h.Direct.Add(1)
		}
	}
}

type Report struct {
	Attempts                                          int
	Wait                                              time.Duration
	Ready                                             bool
	Samples, Sent, Large, LargeSent, Group, GroupSent int
	P50, P95                                          time.Duration
}

// Measure the wait for the first authenticated peer separately. Never
// retry an individual sample once quality measurement has begun.
func (r *Report) contact(ctx context.Context, try func() bool) bool {
	start := time.Now()
	defer func() { r.Wait = time.Since(start) }()
	for r.Attempts < 16 && ctx.Err() == nil {
		if r.Attempts > 0 {
			select {
			case <-ctx.Done():
				return false
			case <-time.After(40 * time.Millisecond):
			}
		}
		r.Attempts++
		if try() {
			r.Ready = true
			return true
		}
	}
	return false
}
func (r Report) Summary() string {
	setup := ""
	if r.Attempts > 0 {
		if !r.Ready {
			return fmt.Sprintf("等待 %.2f 秒，%d 次尝试未获得有效回应。未启动质量测试或广播。\r\n请确认房主测试仍在运行，双方在同一个网络，并重新复制测试码。", r.Wait.Seconds(), r.Attempts)
		}
		setup = fmt.Sprintf("首次回应 %.2f 秒  ·  %d 次尝试\r\n", r.Wait.Seconds(), r.Attempts)
	}
	msg := "未确认单播，请检查网络、房主倒计时和防火墙权限。"
	switch {
	case r.Samples > 0 && r.GroupSent == 0:
		msg = "单播可达，尚未测试广播。"
	case r.Samples > 0 && r.Group == 0:
		msg = "单播可达，定向广播未确认。搜不到房间时优先尝试游戏原生互联网模式。"
	case r.Group > 0 && (r.Samples < rounds || r.Group < broadcasts):
		msg = "两种路径都有回应，但测试中有缺失。请复测后再开局。"
	case r.Group > 0:
		msg = "单播和定向广播都有回应，可尝试在游戏中创建局域网房间。"
	}
	rtt := "样本不足"
	if r.Samples >= 5 {
		rtt = fmt.Sprintf("中位数 %.2f ms", float64(r.P50)/1e6)
	}
	if r.Samples >= 20 {
		rtt += fmt.Sprintf("  ·  P95 %.2f ms", float64(r.P95)/1e6)
	}
	group := "未执行"
	if r.GroupSent > 0 {
		group = fmt.Sprintf("%d/%d", r.Group, r.GroupSent)
	}
	return setup + fmt.Sprintf("%s\r\n单播往返 %d/%d  ·  1280 字节 %d/%d  ·  广播后单播应答 %s\r\n%s", msg, r.Samples, r.Sent, r.Large, r.LargeSent, group, rtt)
}

func exchange(ctx context.Context, c *net.UDPConn, dest, expected netip.AddrPort, key [16]byte, size int, group bool) (time.Duration, bool) {
	if ctx.Err() != nil {
		return 0, false
	}
	p := request(key, size, group)
	if p == nil {
		return 0, false
	}
	want := response(key, p)
	start := time.Now()
	until := start.Add(350 * time.Millisecond)
	if d, ok := ctx.Deadline(); ok && d.Before(until) {
		until = d
	}
	if c.SetDeadline(until) != nil {
		return 0, false
	}
	if _, e := c.WriteToUDPAddrPort(p, dest); e != nil {
		return 0, false
	}
	var b [2048]byte
	for ctx.Err() == nil {
		n, from, e := c.ReadFromUDPAddrPort(b[:])
		if e != nil {
			return 0, false
		}
		if from == expected && hmac.Equal(b[:n], want) {
			return time.Since(start), true
		}
	}
	return 0, false
}
func Check(ctx context.Context, code string, group bool) (Report, error) {
	var r Report
	inv, e := parse(code)
	if e != nil {
		return r, e
	}
	local, e := localFor(inv.peer)
	if e != nil {
		return r, e
	}
	c, e := net.ListenUDP("udp4", net.UDPAddrFromAddrPort(netip.AddrPortFrom(local.Prefix.Addr(), 0)))
	if e != nil {
		return r, errors.New("无法绑定选中的本机网卡")
	}
	defer c.Close()
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	host := netip.AddrPortFrom(inv.peer.Addr(), port)
	if !r.contact(ctx, func() bool {
		_, ok := exchange(ctx, c, host, host, inv.key, contactSize, false)
		return ok
	}) {
		return r, ctx.Err()
	}
	var samples []time.Duration
	for j := 0; j < rounds+broadcasts; j++ {
		isGroup := j >= rounds
		if isGroup && (!group || r.Samples == 0) {
			break
		}
		if j > 0 {
			select {
			case <-ctx.Done():
				return Report{}, ctx.Err()
			case <-time.After(40 * time.Millisecond):
			}
		}
		size := []int{96, 512, 1104, 1280}[j%4]
		dest := host
		if isGroup {
			size = 96
			dest = netip.AddrPortFrom(broadcast(local.Prefix), port)
			r.GroupSent++
		} else {
			r.Sent++
			if size == 1280 {
				r.LargeSent++
			}
		}
		d, ok := exchange(ctx, c, dest, host, inv.key, size, isGroup)
		if ctx.Err() != nil {
			return Report{}, ctx.Err()
		}
		if !ok {
			continue
		}
		if isGroup {
			r.Group++
			continue
		}
		r.Samples++
		if size == 1280 {
			r.Large++
		}
		samples = append(samples, d)
	}
	if len(samples) > 0 {
		slices.Sort(samples)
		r.P50 = samples[(len(samples)-1)/2]
		r.P95 = samples[(len(samples)*95+99)/100-1]
	}
	return r, nil
}
