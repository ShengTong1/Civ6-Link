package netx

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// ===== Wire Protocol v2（与 inc/overlay_proto.h 字节级一致，线上大端）=====

var overlayMagic = [4]byte{0x49, 0x43, 0x56, 0x36} // "ICV6"

const (
	protoTag     = 0x5A
	protoVersion = 0x02

	MsgProbeReq  = 0x20
	MsgProbeResp = 0x21

	ProbeReqLen  = 20
	ProbeRespLen = 48

	HdrFlagHostOrigin  = 0x01
	HdrFlagP2PAllowed  = 0x02
	HdrFlagLobbyActive = 0x04

	ResponderDLL = 1
	ResponderGUI = 2
)

// ProbeResp 测通应答
type ProbeResp struct {
	HdrFlags      byte
	Seq           uint32
	EchoTsMs      uint64
	ResponderKind byte
	LobbyActive   bool
	PeerCount     int
	P2PPolicy     byte
	HostGamePort  uint16
	ObsAddr       netip.AddrPort // 房主看到的我的公网地址/端口
}

func writeHdr(b []byte, msgType, flags byte) {
	copy(b[0:4], overlayMagic[:])
	b[4] = protoTag
	b[5] = protoVersion
	b[6] = msgType
	b[7] = flags
}

func isOverlay(b []byte) bool {
	return len(b) >= 8 && b[0] == overlayMagic[0] && b[1] == overlayMagic[1] &&
		b[2] == overlayMagic[2] && b[3] == overlayMagic[3] && b[4] == protoTag && b[5] == protoVersion
}

// BuildProbeReq 构造 20 字节 PROBE_REQ
func BuildProbeReq(seq uint32, tsMs uint64) []byte {
	b := make([]byte, ProbeReqLen)
	writeHdr(b, MsgProbeReq, 0)
	binary.BigEndian.PutUint32(b[8:], seq)
	binary.BigEndian.PutUint64(b[12:], tsMs)
	return b
}

// ParseProbeReq 解析 PROBE_REQ
func ParseProbeReq(b []byte) (seq uint32, ts uint64, ok bool) {
	if !isOverlay(b) || b[6] != MsgProbeReq || len(b) < ProbeReqLen {
		return 0, 0, false
	}
	return binary.BigEndian.Uint32(b[8:]), binary.BigEndian.Uint64(b[12:]), true
}

// BuildProbeResp 构造 48 字节 PROBE_RESP
func BuildProbeResp(r *ProbeResp) []byte {
	b := make([]byte, ProbeRespLen)
	writeHdr(b, MsgProbeResp, r.HdrFlags)
	binary.BigEndian.PutUint32(b[8:], r.Seq)
	binary.BigEndian.PutUint64(b[12:], r.EchoTsMs)
	b[20] = r.ResponderKind
	if r.LobbyActive {
		b[21] = 1
	}
	b[22] = byte(r.PeerCount)
	b[23] = r.P2PPolicy
	binary.BigEndian.PutUint16(b[24:], r.HostGamePort)
	if r.ObsAddr.IsValid() {
		a := r.ObsAddr.Addr().Unmap()
		if a.Is4() {
			b[26] = 1
			v := a.As4()
			copy(b[32:], v[:])
		} else {
			b[26] = 2
			v := a.As16()
			copy(b[32:], v[:])
		}
		binary.BigEndian.PutUint16(b[28:], r.ObsAddr.Port())
	}
	return b
}

// ParseProbeResp 解析 PROBE_RESP
func ParseProbeResp(b []byte) (*ProbeResp, bool) {
	if !isOverlay(b) || b[6] != MsgProbeResp || len(b) < ProbeRespLen {
		return nil, false
	}
	r := &ProbeResp{
		HdrFlags:      b[7],
		Seq:           binary.BigEndian.Uint32(b[8:]),
		EchoTsMs:      binary.BigEndian.Uint64(b[12:]),
		ResponderKind: b[20],
		LobbyActive:   b[21] != 0,
		PeerCount:     int(b[22]),
		P2PPolicy:     b[23],
		HostGamePort:  binary.BigEndian.Uint16(b[24:]),
	}
	port := binary.BigEndian.Uint16(b[28:])
	switch b[26] {
	case 1:
		var a [4]byte
		copy(a[:], b[32:36])
		r.ObsAddr = netip.AddrPortFrom(netip.AddrFrom4(a), port)
	case 2:
		var a [16]byte
		copy(a[:], b[32:48])
		r.ObsAddr = netip.AddrPortFrom(netip.AddrFrom16(a), port)
	}
	return r, true
}

// ===== 客机：一键测通 =====

// ProbeOutcome 测通结果分类
type ProbeOutcome int

const (
	ProbeOK          ProbeOutcome = iota // 收到应答
	ProbeConnReset                       // 收到 ICMP 端口不可达（10054）：网络通，但对方端口没人监听
	ProbeTimeout                         // 无任何回应：防火墙/光猫拦截或地址错误
	ProbeNoRoute                         // 本机没有到该地址族的路由（如无 IPv6）
	ProbeResolveFail                     // 域名解析失败
	ProbeLocalError                      // 本机其它错误
	ProbeWrongAdapter
)

// PortProbe 单个端口的探测结果
type PortProbe struct {
	Port    int
	Outcome ProbeOutcome
	RTT     time.Duration
	Resp    *ProbeResp
	Err     error
}

var probeSeq uint32

func probeOnePortGo(ctx context.Context, target netip.Addr, port int, timeout time.Duration) PortProbe {
	res := PortProbe{Port: port, Outcome: ProbeTimeout}
	if ctx.Err() != nil {
		return res
	}
	raddr := net.UDPAddrFromAddrPort(netip.AddrPortFrom(target, uint16(port)))
	network := "udp4"
	if target.Is6() && !target.Is4In6() {
		network = "udp6"
	}
	conn, err := net.DialUDP(network, nil, raddr)
	if err != nil {
		res.Outcome, res.Err = classifySendErr(err)
		return res
	}
	defer conn.Close()
	if vpnFor(target) != "" {
		adapters, err := ListAdapters()
		if err != nil || !virtualRoute(target, conn.LocalAddr().(*net.UDPAddr).AddrPort().Addr(), adapters) {
			res.Outcome = ProbeWrongAdapter
			return res
		}
	}
	stopRead := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stopRead()

	deadline := time.Now().Add(timeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = conn.SetReadDeadline(deadline)

	seqBase := atomic.AddUint32(&probeSeq, 16)
	sent := map[uint32]time.Time{}
	var sendMu sync.Mutex
	send := func(i uint32) error {
		seq := seqBase + i
		sendMu.Lock()
		started := time.Now()
		sent[seq] = started
		sendMu.Unlock()
		_, err := conn.Write(BuildProbeReq(seq, uint64(started.UnixMilli())))
		return err
	}
	if err := send(0); err != nil {
		res.Outcome, res.Err = classifySendErr(err)
		return res
	}
	// 后台重发（UDP 可能丢包）：300ms、800ms、1500ms
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for i, d := range []time.Duration{300, 500, 700} {
			select {
			case <-stop:
				return
			case <-ctx.Done():
				return
			case <-time.After(d * time.Millisecond):
				_ = send(uint32(i + 1))
			}
		}
	}()

	buf := make([]byte, 2048)
	sawReset := false
	for {
		n, err := conn.Read(buf)
		if err != nil {
			if isConnReset(err) {
				// 对方回了 ICMP 端口不可达；继续等其它重发，可能 DLL 稍后开始监听
				sawReset = true
				if time.Until(deadline) > 0 {
					continue
				}
			}
			if sawReset {
				res.Outcome = ProbeConnReset
				res.Err = err
				return res
			}
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				res.Outcome = ProbeTimeout
				return res
			}
			res.Outcome, res.Err = classifySendErr(err)
			return res
		}
		r, ok := ParseProbeResp(buf[:n])
		if !ok {
			continue
		}
		sendMu.Lock()
		t0, known := sent[r.Seq]
		sendMu.Unlock()
		if !known || uint64(t0.UnixMilli()) != r.EchoTsMs {
			continue
		}
		res.Outcome = ProbeOK
		res.RTT = time.Since(t0)
		res.Resp = r
		return res
	}
}

func isConnReset(err error) bool {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return errno == 10054 // WSAECONNRESET
	}
	return false
}

func classifySendErr(err error) (ProbeOutcome, error) {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		switch errno {
		case 10051, 10065, 10049, 10047: // 网络不可达 / 主机不可达 / 地址不可用 / 地址族不支持
			return ProbeNoRoute, err
		case 10054:
			return ProbeConnReset, err
		}
	}
	return ProbeLocalError, err
}

// Responder 在 62056 / 62900（IPv4 + IPv6）上应答 PROBE_REQ（responder_kind=2）。
// 仅用于开房前测通，必须在注入/建房前关闭以免占用游戏端口。
type Responder struct {
	mu      sync.Mutex
	conns   []*net.UDPConn
	running bool
	Hits    atomic.Int64
	OnHit   func(from netip.AddrPort)
}

// Start 启动；返回成功监听的地址列表与失败信息
func (r *Responder) Start() (listening []string, failed []string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.running {
		return nil, nil, errors.New("测通应答已在运行")
	}
	type ep struct {
		network string
		addr    string
	}
	eps := []ep{
		{"udp4", fmt.Sprintf("0.0.0.0:%d", GamePort)},
		{"udp6", fmt.Sprintf("[::]:%d", GamePort)},
		{"udp4", fmt.Sprintf("0.0.0.0:%d", LobbyPortFirst)},
		{"udp6", fmt.Sprintf("[::]:%d", LobbyPortFirst)},
	}
	for _, e := range eps {
		ua, _ := net.ResolveUDPAddr(e.network, e.addr)
		c, lerr := net.ListenUDP(e.network, ua)
		if lerr != nil {
			failed = append(failed, e.addr+"（"+TranslateError(lerr)+"）")
			continue
		}
		r.conns = append(r.conns, c)
		listening = append(listening, e.addr)
		go r.serve(c)
	}
	if len(r.conns) == 0 {
		return nil, failed, errors.New("所有端口都被占用（游戏可能已经建房），无需测通应答")
	}
	r.running = true
	return listening, failed, nil
}

func (r *Responder) serve(c *net.UDPConn) {
	buf := make([]byte, 2048)
	for {
		n, from, err := c.ReadFromUDPAddrPort(buf)
		if err != nil {
			if isConnReset(err) {
				continue
			}
			return // closed
		}
		seq, ts, ok := ParseProbeReq(buf[:n])
		if !ok {
			continue
		}
		resp := BuildProbeResp(&ProbeResp{
			HdrFlags:      HdrFlagHostOrigin,
			Seq:           seq,
			EchoTsMs:      ts,
			ResponderKind: ResponderGUI,
			HostGamePort:  GamePort,
			ObsAddr:       netip.AddrPortFrom(from.Addr().Unmap(), from.Port()),
		})
		_, _ = c.WriteToUDPAddrPort(resp, from)
		r.Hits.Add(1)
		if cb := r.OnHit; cb != nil {
			cb(from)
		}
	}
}

// Stop 停止并释放端口
func (r *Responder) Stop() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.conns {
		_ = c.Close()
	}
	r.conns = nil
	r.running = false
}

// Running 是否运行中
func (r *Responder) Running() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.running
}
