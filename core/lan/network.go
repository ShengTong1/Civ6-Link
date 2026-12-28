// Package lan checks a pair of consenting assistants on an existing IPv4 LAN.
package lan

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"time"
)

type Network struct {
	Prefix netip.Prefix
	Name   string
}

func broadcast(p netip.Prefix) netip.Addr {
	b := p.Addr().As4()
	binary.BigEndian.PutUint32(b[:], binary.BigEndian.Uint32(b[:])|(^uint32(0)>>p.Bits()))
	return netip.AddrFrom4(b)
}

func hostIP(p netip.Prefix) bool {
	if !p.IsValid() || !p.Addr().Is4() || p.Bits() < 8 || p.Bits() > 30 {
		return false
	}
	a := p.Addr()
	if a == p.Masked().Addr() || a == broadcast(p) {
		return false
	}
	b := a.As4()
	return a.IsPrivate() && p.Masked().Addr().IsPrivate() && broadcast(p).IsPrivate() || b[0] == 26 || b[0] == 25
}
func usable(n Network) bool {
	if !hostIP(n.Prefix) {
		return false
	}
	name := strings.ToLower(n.Name)
	switch n.Prefix.Addr().As4()[0] {
	case 26:
		return strings.Contains(name, "radmin")
	case 25:
		return strings.Contains(name, "hamachi")
	}
	return true
}
func Networks() ([]Network, error) {
	ifs, e := net.Interfaces()
	if e != nil {
		return nil, errors.New("无法读取网卡")
	}
	var out []Network
	for _, i := range ifs {
		if i.Flags&net.FlagUp == 0 || i.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, e := i.Addrs()
		if e != nil {
			continue
		}
		for _, a := range addrs {
			p, e := netip.ParsePrefix(a.String())
			if e == nil && usable(Network{p, i.Name}) {
				out = append(out, Network{p, i.Name})
			}
		}
	}
	return out, nil
}
func route(peer netip.Prefix, n Network) error {
	if !hostIP(peer) || !usable(n) || peer.Masked() != n.Prefix.Masked() {
		return errors.New("系统未选中与房主同网段的网卡。请核对双方网络和掩码，使用 Radmin 时请先加入同一虚拟网络。")
	}
	if peer.Addr() == n.Prefix.Addr() {
		return errors.New("这是本机的测试码，请交给另一台设备。")
	}
	return nil
}
func localFor(peer netip.Prefix) (Network, error) {
	none := Network{}
	list, e := Networks()
	if e != nil {
		return none, e
	}
	found := false
	for _, n := range list {
		if n.Prefix.Addr() == peer.Addr() {
			return none, errors.New("请在另一台设备上输入测试码。")
		}
		if route(peer, n) == nil {
			found = true
		}
	}
	if !found {
		return none, errors.New("没有匹配的本机网卡。请加入房主所在的局域网或同一个虚拟网络。")
	}
	// UDP connect queries the OS route without sending a datagram.
	c, e := net.DialTimeout("udp4", netip.AddrPortFrom(peer.Addr(), port).String(), time.Second)
	if e != nil {
		return none, errors.New("没有到房主的可用路由")
	}
	defer c.Close()
	ip := c.LocalAddr().(*net.UDPAddr).AddrPort().Addr()
	for _, n := range list {
		if n.Prefix.Addr() == ip && route(peer, n) == nil {
			return n, nil
		}
	}
	return none, errors.New("系统选路与房主网段不匹配，已停止。请确认使用的是同一张虚拟网卡。")
}

type invite struct {
	peer netip.Prefix
	key  [16]byte
}

func newInvite(n Network) (invite, error) {
	if !usable(n) {
		return invite{}, errors.New("请选择局域网或受支持的虚拟局域网 IPv4 网卡")
	}
	i := invite{peer: n.Prefix}
	_, e := rand.Read(i.key[:])
	return i, e
}

const prefix = "CLAN1-"

func (i invite) code() string {
	ip := i.peer.Addr().As4()
	b := append(ip[:], byte(i.peer.Bits()))
	return prefix + base64.RawURLEncoding.EncodeToString(append(b, i.key[:]...))
}
func parse(code string) (invite, error) {
	var i invite
	bad := errors.New("请输入完整的 CLAN1 测试码，保留大小写。请勿使用游戏加入码或 ICV6 地址码。")
	code = strings.TrimSpace(code)
	if len(code) != len(prefix)+28 || !strings.HasPrefix(code, prefix) {
		return i, bad
	}
	b, e := base64.RawURLEncoding.Strict().DecodeString(code[len(prefix):])
	if e != nil || len(b) != 21 {
		return i, bad
	}
	i.peer = netip.PrefixFrom(netip.AddrFrom4([4]byte(b[:4])), int(b[4]))
	if !hostIP(i.peer) {
		return invite{}, bad
	}
	copy(i.key[:], b[5:])
	return i, nil
}
func Preview(code string) (string, error) {
	inv, e := parse(code)
	if e != nil {
		return "", e
	}
	n, e := localFor(inv.peer)
	if e != nil {
		return "", e
	}
	return fmt.Sprintf("%s  →  %s", n.Name, inv.peer.Addr()), nil
}
