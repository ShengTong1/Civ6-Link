package netx

import "net/netip"

// For ranges labelled as Radmin or Hamachi, require the UDP socket to
// actually use the identified VPN adapter. IP range alone is not evidence.
func vpnFor(a netip.Addr) string {
	if a.Is4() {
		switch a.As4()[0] {
		case 26:
			return "Radmin VPN"
		case 25:
			return "Hamachi"
		}
	}
	return ""
}
func virtualRoute(target, source netip.Addr, adapters []AdapterInfo) bool {
	expected := vpnFor(target)
	if expected == "" {
		return true
	}
	for _, a := range adapters {
		_, name := detectVLAN(a.Name, a.Desc)
		if !a.Up || name != expected {
			continue
		}
		for _, ip := range a.IPv4 {
			if source.String() == ip && vpnFor(source) == expected {
				return true
			}
		}
	}
	return false
}
