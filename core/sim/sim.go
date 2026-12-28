// Package sim exercises real loopback sockets only. It cannot target external hosts.
package sim

import (
	"bytes"
	"civlink/core/netx"
	"encoding/binary"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"time"
)

type Report struct {
	Players, Directions, Packets, Fanout int
	P95                                  time.Duration
}

func (r Report) String() string {
	timing := fmt.Sprintf("%.2f ms", float64(r.P95)/1e6)
	if r.P95 < 10*time.Microsecond {
		timing = "低于 0.01 ms 或计时精度"
	}
	return fmt.Sprintf("%d 个模拟端  ·  %d 个单向组合  ·  %d 份载荷  ·  群发 %d 份  ·  本机交付 P95 %s", r.Players, r.Directions, r.Packets, r.Fanout, timing)
}
func Run(n int) (Report, error) {
	r := Report{Players: n}
	if n < 2 || n > 8 {
		return r, fmt.Errorf("模拟端数需在 2 到 8 之间")
	}
	sockets := make([]*net.UDPConn, n)
	for i := range sockets {
		c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			return r, err
		}
		defer c.Close()
		sockets[i] = c
	}
	var durations []time.Duration
	payload := func(a, b, size, seq int) []byte {
		data := bytes.Repeat([]byte{byte(seq)}, size)
		binary.BigEndian.PutUint32(data, uint32(seq))
		data[4] = byte(a)
		data[5] = byte(b)
		return data
	}
	receive := func(a, b int, want []byte) error {
		buf := make([]byte, 1400)
		sockets[b].SetReadDeadline(time.Now().Add(time.Second))
		count, src, err := sockets[b].ReadFromUDP(buf)
		if err != nil {
			return err
		}
		if src.String() != sockets[a].LocalAddr().String() || !bytes.Equal(buf[:count], want) {
			return fmt.Errorf("模拟端 %d 收到意外来源或内容", b)
		}
		return nil
	}
	for i := range sockets {
		for j := range sockets {
			if i == j {
				continue
			}
			r.Directions++
			for _, size := range []int{32, 64, 128, 256, 512, 1100, 1200, 1280} {
				data := payload(i, j, size, r.Packets)
				start := time.Now()
				if _, err := sockets[i].WriteToUDP(data, sockets[j].LocalAddr().(*net.UDPAddr)); err != nil {
					return r, err
				}
				if err := receive(i, j, data); err != nil {
					return r, err
				}
				durations = append(durations, time.Since(start))
				r.Packets++
			}
		}
	}
	// Controlled fan-out: one copy per receiver, none left queued, including sender.
	for j := 1; j < n; j++ {
		if _, err := sockets[0].WriteToUDP(payload(0, 255, 64, 1), sockets[j].LocalAddr().(*net.UDPAddr)); err != nil {
			return r, err
		}
	}
	for j := 1; j < n; j++ {
		if err := receive(0, j, payload(0, 255, 64, 1)); err != nil {
			return r, err
		}
		r.Fanout++
	}
	for _, s := range sockets {
		s.SetReadDeadline(time.Now().Add(8 * time.Millisecond))
		_, _, e := s.ReadFromUDP(make([]byte, 1400))
		if ne, ok := e.(net.Error); !ok || !ne.Timeout() {
			return r, fmt.Errorf("队列未清空或套接字读取异常")
		}
	}
	slices.Sort(durations)
	r.P95 = durations[(95*len(durations)+99)/100-1]
	return r, nil
}
func Suite() (string, error) {
	text := "本机 UDP 回环模拟 · 不代表实际对局或公网性能\r\n"
	for _, a := range []string{"192.0.2.1", "2001:db8::1"} {
		code, e := netx.EncodeShareCode(netip.MustParseAddr(a))
		if e != nil {
			return text, e
		}
		in, e := netx.ParseHostInput(netx.InviteText(a, code))
		if e != nil || in.Host != a {
			return text, fmt.Errorf("邀请回读失败")
		}
	}
	text += "IPv4 与 IPv6 邀请文本回读通过\r\n"
	for _, n := range []int{2, 3, 4, 6, 8} {
		r, e := Run(n)
		if e != nil {
			return text, e
		}
		text += r.String() + "\r\n"
	}
	return text, nil
}
