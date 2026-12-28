package netx

import (
	"net/netip"
	"strings"
)

// LocalAddr 本机一个可用于联机的地址
type LocalAddr struct {
	Addr        netip.Addr
	Kind        AddrKind
	Adapter     string // 网卡友好名
	AdapterDesc string // 网卡描述
	VLANName    string // 识别出的虚拟局域网软件名
	Temporary   bool   // IPv6 临时地址
	External    bool   // 通过公网出口检测到的地址（位于路由器 NAT/DMZ 之后，不在本机网卡上）
	Recommended bool
	Note        string
}

// TypeLabel 表格"类型"列
func (l *LocalAddr) TypeLabel() string {
	switch l.Kind {
	case KindIPv6:
		if l.Addr.Is6() && l.Addr.As16()[0]&0xfe == 0xfc {
			if l.VLANName != "" {
				return "虚拟网 IPv6 · " + l.VLANName
			}
			return "内网 IPv6"
		}
		if l.Temporary {
			return "公网 IPv6（临时）"
		}
		return "公网 IPv6"
	case KindIPv4VLAN:
		return "虚拟局域网 · " + l.VLANName
	case KindIPv4LAN:
		return "局域网 IPv4"
	case KindIPv4Public:
		if l.External {
			return "公网 IPv4 (NAT)"
		}
		return "公网 IPv4"
	}
	return l.Kind.String()
}

// AdapterInfo 网卡概况（诊断页使用）
type AdapterInfo struct {
	Name     string
	Desc     string
	Up       bool
	IsVLAN   bool
	VLANName string
	IPv4     []string
	IPv6     []string
	HasGWv4  bool
	HasGWv6  bool
	Metric4  uint32
}

var vlanKeywords = []struct{ kw, name string }{
	{"tailscale", "Tailscale"},
	{"zerotier", "ZeroTier"},
	{"openvpn", "OpenVPN"},
	{"tap-windows", "OpenVPN/TAP"},
	{"tap-win32", "OpenVPN/TAP"},
	{"wireguard", "WireGuard"},
	{"radmin", "Radmin VPN"},
	{"hamachi", "Hamachi"},
	{"logmein", "Hamachi"},
	{"n2n", "n2n"},
	{"皎月", "皎月连"},
	{"jiaoyue", "皎月连"},
	{"sakura", "SakuraFrp"},
	{"softether", "SoftEther"},
	{"vpn", "VPN"},
	{"npcap loopback", "Npcap"},
}

func detectVLAN(name, desc string) (bool, string) {
	s := strings.ToLower(name + " " + desc)
	for _, k := range vlanKeywords {
		if strings.Contains(s, k.kw) {
			return true, k.name
		}
	}
	return false, ""
}

func isIgnoredAdapter(name, desc string) bool {
	s := strings.ToLower(name + " " + desc)
	for _, kw := range []string{"vmware", "virtualbox", "hyper-v", "vethernet", "wsl", "loopback", "bluetooth", "isatap", "teredo", "6to4"} {
		if strings.Contains(s, kw) {
			return true
		}
	}
	return false
}
