// Package quality only keeps data suitable for a local diagnostic summary.
package quality

import (
	"civlink/core/ipc"
	"fmt"
	"slices"
	"strings"
	"time"
)

type sample struct {
	at  time.Time
	rtt int
}
type record struct {
	key                       string
	id, link, state, switches int
	values                    []sample
	last, peak                time.Duration
	rx, tx                    uint64
}
type History struct {
	session string
	overlay string
	at      time.Time
	rows    []record
	events  []string
	next    int
}

func (h *History) Reset() { *h = History{} }
func path(k int) string {
	switch k {
	case ipc.LinkP2P:
		return "P2P 直连"
	case ipc.LinkRelay:
		return "房主中继"
	case ipc.LinkHostDirect:
		return "直连房主"
	case ipc.LinkNative:
		return "原生网络"
	}
	return "待确认"
}
func state(k int) string {
	switch k {
	case ipc.PeerConnected:
		return "在线"
	case ipc.PeerConnecting:
		return "连接中"
	case ipc.PeerTimeout:
		return "超时"
	}
	return "未知"
}
func (h *History) log(id int, what string) {
	h.events = append(h.events, fmt.Sprintf("%s   玩家 %02d   %s", h.at.Local().Format("15:04:05"), id, what))
	if len(h.events) > 40 {
		h.events = h.events[1:]
	}
}
func (h *History) Observe(s *ipc.Snapshot) {
	if s == nil || !s.Alive {
		h.Reset()
		return
	}
	epoch := fmt.Sprint(s.PID, "/", s.StartTime.UnixMilli(), "/", s.HostEpoch, "/", s.Role, "/", s.LocalVIP)
	if h.session != epoch {
		h.Reset()
		h.session = epoch
	}
	if !s.LastUpdate.After(h.at) {
		return
	}
	h.at = s.LastUpdate
	role := "等待房主"
	switch {
	case s.Role == 1:
		role = "房主"
	case s.Has(ipc.FlagHostConnected):
		role = "房主 RTT " + ms(s.HostRTT)
	case s.Has(ipc.FlagSearching):
		role = "搜索房间中"
	}
	h.overlay = fmt.Sprintf("覆盖网  ·  %s  ·  直连 %d  ·  中继 %d  ·  发现分发 %d  ·  本地丢弃 %d", role, s.Direct, s.Relayed, s.Fanout, s.Dropped)
	old := map[string]record{}
	for _, r := range h.rows {
		old[r.key] = r
	}
	h.rows = nil
	for _, p := range s.Peers {
		// Keep the same peer across direct/relay endpoint changes. A departure,
		// counter reset or new host epoch invalidates the old observation.
		key := p.VIP.String()
		if !p.VIP.IsValid() || p.VIP.IsUnspecified() {
			key = "native|" + p.RealAddr
		}
		r, exists := old[key]
		delete(old, key)
		if !exists || r.rx > p.RxPackets || r.tx > p.TxPackets {
			h.next++
			r = record{key: key, id: h.next}
			h.log(r.id, "首次观察 · "+state(p.State)+" · "+path(p.LinkType))
		} else {
			if p.LinkType != r.link {
				r.switches++
				h.log(r.id, path(r.link)+" → "+path(p.LinkType))
			}
			if p.State != r.state {
				h.log(r.id, state(p.State))
			}
		}
		r.link, r.state, r.rx, r.tx = p.LinkType, p.State, p.RxPackets, p.TxPackets
		r.last = p.LastSeen
		r.peak = max(r.peak, r.last)
		cutoff := h.at.Add(-time.Minute)
		for len(r.values) > 0 && !r.values[0].at.After(cutoff) {
			r.values = r.values[1:]
		}
		// One snapshot per second at most, including unknown RTT values.
		v := sample{h.at, p.RTT}
		if n := len(r.values); n > 0 && r.values[n-1].at.Unix() == h.at.Unix() {
			r.values[n-1] = v
		} else {
			r.values = append(r.values, v)
		}
		h.rows = append(h.rows, r)
	}
	for _, r := range old {
		h.log(r.id, "离开当前列表")
	}
	slices.SortFunc(h.rows, func(a, b record) int { return a.id - b.id })
}

type Row struct{ Player, State, Path, RTT, P50, P95, Peak, Changes, Count string }

func ms(n int) string {
	if n < 0 {
		return "—"
	}
	return fmt.Sprintf("%d ms", n)
}
func quant(v []int, q int) string {
	if len(v) < 5 || q == 95 && len(v) < 20 {
		return "样本不足"
	}
	return ms(v[(len(v)*q+99)/100-1])
}
func (h *History) Rows() []Row {
	rows := make([]Row, 0, len(h.rows))
	for _, r := range h.rows {
		a := []int{}
		for _, v := range r.values {
			if v.rtt >= 0 {
				a = append(a, v.rtt)
			}
		}
		slices.Sort(a)
		rows = append(rows, Row{fmt.Sprintf("玩家 %02d", r.id), state(r.state), path(r.link), ms(r.values[len(r.values)-1].rtt), quant(a, 50), quant(a, 95), fmt.Sprintf("%.1f s", r.peak.Seconds()), fmt.Sprint(r.switches), fmt.Sprint(len(a))})
	}
	return rows
}
func (h *History) Overlay() string {
	if h.overlay == "" {
		return "未收到有效 ICV6 状态。可在「开始联机」查看注入状态，或在「云中继」查看房间状态。"
	}
	return h.overlay
}
func (h *History) Events() string {
	if len(h.events) == 0 {
		return "尚无状态变化"
	}
	var s strings.Builder
	for i := len(h.events) - 1; i >= 0; i-- {
		s.WriteString(h.events[i] + "\r\n")
	}
	return s.String()
}

// Summary constructs an allow-listed report. Do not concatenate snapshots or raw logs.
func (h *History) Summary() string {
	var b strings.Builder
	fmt.Fprintf(&b, "玩家记录 %d 位  ·  RTT 窗口 60 秒\r\n", len(h.rows))
	for _, r := range h.Rows() {
		fmt.Fprintf(&b, "%s  %s  %s  当前 %s  P50 %s  P95 %s  样本 %s  最长未活跃 %s  切换 %s 次\r\n", r.Player, r.State, r.Path, r.RTT, r.P50, r.P95, r.Count, r.Peak, r.Changes)
	}
	if h.overlay != "" {
		b.WriteString(h.overlay + "\r\n")
	}
	b.WriteString("端到端丢包率未测。无流量不代表断线。\r\n")
	b.WriteString(h.Events())
	return b.String()
}
