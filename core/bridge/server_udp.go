package bridge

import "net"

// An explicit wildcard IP selects a single family, just like an explicit
// interface address. In particular 0.0.0.0 must open an IPv4 socket.
func listenServerUDP(bind string) (*net.UDPConn, error) {
	addr, err := net.ResolveUDPAddr("udp", bind)
	if err != nil {
		return nil, err
	}
	network := "udp"
	if addr.IP.To4() != nil {
		network = "udp4"
	} else if addr.IP != nil {
		network = "udp6"
	}
	return net.ListenUDP(network, addr)
}
