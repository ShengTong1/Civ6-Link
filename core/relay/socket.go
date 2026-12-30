package relay

import (
	"civlink/core/netx"
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
)

type clientSocket struct {
	*net.UDPConn
	remote        netip.AddrPort
	read          func([]byte) (int, *net.UDPAddr, error)
	write         func([]byte) (int, error)
	pinned        *netx.PinnedConn
	nic           *netx.ResolvedNIC
	remaining     []netip.Addr
	requirePublic bool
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
	return openSocketForTargets(ctx, targets, uint16(n), cfg.requirePublic, nic)
}

func openSocketForTargets(ctx context.Context, targets []netip.Addr, port uint16, requirePublic bool, nic *netx.ResolvedNIC) (*clientSocket, error) {
	var err error
	for i, target := range targets {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		target = target.Unmap()
		if requirePublic && !publicIP(target) {
			continue
		}
		if nic != nil && (target.Is4() && !nic.HasIPv4() || target.Is6() && !nic.HasIPv6()) {
			continue
		}
		remote := netip.AddrPortFrom(target, port)
		family := "udp6"
		if target.Is4() {
			family = "udp4"
		}
		if nic != nil {
			if s, bindErr := openPinned(ctx, family, remote, nic); bindErr == nil {
				s.remaining, s.requirePublic = targets[i+1:], requirePublic
				return s, nil
			} else {
				err = errors.Join(err, fmt.Errorf("CVLR v2: pinned relay address %s: %w", remote, bindErr))
			}
			continue
		}
		conn, bindErr := net.ListenUDP(family, nil)
		if bindErr == nil {
			tuneClientSocket(conn)
			return &clientSocket{UDPConn: conn, remote: remote, remaining: targets[i+1:], requirePublic: requirePublic, read: conn.ReadFromUDP, write: func(buf []byte) (int, error) {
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
	if err := p.CheckDestination(to); err != nil {
		p.Conn().Close()
		return nil, err
	}
	tuneClientSocket(p.Conn())
	return &clientSocket{UDPConn: p.Conn(), remote: remote, read: p.ReadFromPinned, write: func(buf []byte) (int, error) {
		return p.WriteToPinned(buf, to)
	}, pinned: p, nic: nic}, nil
}

// tuneClientSocket raises the kernel UDP buffers used by the client
// association. The defaults (64 KiB on Windows/Linux) cover only ~50 ms of a
// 1136-byte, 20 ms stream; bursty arrivals and scheduling stalls then surface
// as silent receive-buffer drops that look like network loss. Failures are
// ignored because the OS may cap the request.
func tuneClientSocket(conn *net.UDPConn) {
	if conn == nil {
		return
	}
	_ = conn.SetReadBuffer(2 << 20)
	_ = conn.SetWriteBuffer(1 << 20)
}
