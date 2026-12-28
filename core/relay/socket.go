package relay

import (
	"civlink/core/netx"
	"context"
	"errors"
	"net"
	"net/netip"
)

type clientSocket struct {
	*net.UDPConn
	remote netip.AddrPort
	read   func([]byte) (int, *net.UDPAddr, error)
	write  func([]byte) (int, error)
}

func openSocket(ctx context.Context, cfg ClientConfig) (*clientSocket, error) {
	host, port, _ := net.SplitHostPort(cfg.Endpoint)
	targets, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil, err
	}
	n, err := net.DefaultResolver.LookupPort(ctx, "udp", port)
	if err != nil {
		return nil, err
	}
	var nic *netx.ResolvedNIC
	if !cfg.NICSelection.IsAuto() {
		nic, err = netx.ResolveNIC(cfg.NICSelection)
		if err != nil {
			return nil, err
		}
	}
	for _, target := range targets {
		target = target.Unmap()
		if cfg.requirePublic && !publicIP(target) {
			continue
		}
		if nic != nil && (target.Is4() && !nic.HasIPv4() || target.Is6() && !nic.HasIPv6()) {
			continue
		}
		remote := netip.AddrPortFrom(target, uint16(n))
		family := "udp6"
		if target.Is4() {
			family = "udp4"
		}
		if nic != nil {
			if s, bindErr := openPinned(ctx, family, remote, nic); bindErr == nil {
				return s, nil
			} else {
				err = bindErr
			}
			continue
		}
		conn, bindErr := net.ListenUDP(family, nil)
		if bindErr == nil {
			return &clientSocket{conn, remote, conn.ReadFromUDP, func(buf []byte) (int, error) {
				return conn.WriteToUDPAddrPort(buf, remote)
			}}, nil
		}
		err = bindErr
	}
	if err == nil {
		err = errors.New("CVLR v2: no usable UDP address for the relay")
	}
	return nil, err
}

func openPinned(ctx context.Context, family string, remote netip.AddrPort, nic *netx.ResolvedNIC) (*clientSocket, error) {
	p, err := netx.ListenPinnedUDP(ctx, family, nil, nic)
	if err != nil {
		return nil, err
	}
	to := net.UDPAddrFromAddrPort(remote)
	return &clientSocket{p.Conn(), remote, p.ReadFromPinned, func(buf []byte) (int, error) {
		return p.WriteToPinned(buf, to)
	}}, nil
}
