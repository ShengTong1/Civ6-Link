package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/netip"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"civlink/core/netx"
)

const probePrefix = "civlink-nicprobe/1 "

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 1 && args[0] == "list" {
		adapters, err := netx.ListSessionAdapters()
		if err != nil {
			return err
		}
		for _, a := range adapters {
			fmt.Printf("name=%q guid=%s desc=%q up=%t ifIndex4=%d ifIndex6=%d metric4=%d metric6=%d gateway4=%t gateway6=%t\n",
				a.Name, a.ID, a.Desc, a.Up, a.IfIndex4, a.IfIndex6, a.Metric4, a.Metric6, a.HasGWv4, a.HasGWv6)
			for _, addr := range a.Addrs {
				fmt.Printf("  address=%s scope=%d dadReady=%t\n", netip.PrefixFrom(addr.Addr, addr.PrefixLen), addr.ScopeID, addr.DADOK)
			}
		}
		return nil
	}
	if len(args) == 0 || (args[0] != "echo" && args[0] != "listen" && args[0] != "send") {
		return errors.New("usage: nicprobe list | echo [flags] | send [flags]")
	}
	role := args[0]
	flags := flag.NewFlagSet(role, flag.ContinueOnError)
	selector := flags.String("nic", "auto", "adapter GUID, local IP, alias, or auto")
	defaultPort := 65123
	if role == "send" {
		defaultPort = 0
	}
	port := flags.Int("port", defaultPort, "local UDP port (0 for ephemeral)")
	bind := flags.String("bind", "", "explicit local UDP IP:port")
	network := flags.String("network", "udp4", "UDP family for a listener without an explicit bind")
	seconds := flags.Int("seconds", 15, "echo/listen lifetime in seconds")
	target := flags.String("target", "", "send destination IP:port")
	count := flags.Int("count", 5, "number of send attempts")
	timeout := flags.Duration("timeout", time.Second, "maximum wait per probe")
	interval := flags.Duration("interval", 100*time.Millisecond, "pause between attempts")
	payload := flags.String("payload", "", "optional probe text")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	if flags.NArg() != 0 || *port < 0 || *port > 65535 || *seconds < 1 || *seconds > 86400 ||
		*count < 1 || *timeout <= 0 || *interval < 0 || len(*payload) > 1000 {
		return errors.New("invalid arguments")
	}
	local := &net.UDPAddr{Port: *port}
	if *bind != "" {
		address, err := netip.ParseAddrPort(*bind)
		if err != nil {
			return fmt.Errorf("bind: %w", err)
		}
		local = net.UDPAddrFromAddrPort(address)
		*network = family(address.Addr())
	}
	var remote netip.AddrPort
	if role == "send" {
		var err error
		remote, err = netip.ParseAddrPort(*target)
		if err != nil || remote.Port() == 0 || !remote.Addr().IsGlobalUnicast() && !remote.Addr().IsLinkLocalUnicast() && !remote.Addr().IsLoopback() {
			return errors.New("send requires a unicast -target IP:port")
		}
		*network = family(remote.Addr())
		if local.IP != nil && family(local.AddrPort().Addr()) != *network {
			return errors.New("bind and target address families differ")
		}
	}
	if *network != "udp4" && *network != "udp6" {
		return errors.New("network must be udp4 or udp6")
	}
	nic, err := resolve(*selector, local)
	if err != nil {
		return err
	}
	if nic == nil {
		fmt.Println("resolved=auto interface=system")
		if remote.IsValid() && (local.IP == nil || local.IP.IsUnspecified()) {
			showRoute(*network, remote)
		}
	} else {
		fmt.Printf("resolved=pinned name=%q guid=%s ifIndex4=%d ifIndex6=%d ipv4=%s ipv6=%s\n",
			nic.Adapter.Name, nic.AdapterID, nic.IfIndex4, nic.IfIndex6, nic.IPv4, nic.IPv6)
	}
	conn, err := netx.ListenPinnedUDP(context.Background(), *network, local, nic)
	if err != nil {
		return err
	}
	defer conn.Close()
	fmt.Printf("ready role=%s utc=%s network=%s local=%s\n", role, timestamp(), *network, conn.LocalAddr())
	defer func() {
		received, dropped, readErrs := conn.Stats()
		fmt.Printf("stats utc=%s received=%d dropped=%d readErrs=%d\n", timestamp(), received, dropped, readErrs)
	}()
	if role == "send" {
		return send(conn, net.UDPAddrFromAddrPort(remote), *count, *timeout, *interval, *payload)
	}
	return listen(conn, time.Duration(*seconds)*time.Second, role == "echo")
}

func family(ip netip.Addr) string {
	return netx.PinnedUDPFamily(ip.Unmap())
}

func resolve(selector string, local *net.UDPAddr) (*netx.ResolvedNIC, error) {
	if strings.EqualFold(selector, "auto") {
		return netx.ResolveNIC(netx.NICSelection{Mode: netx.NICModeAuto})
	}
	adapters, err := netx.ListSessionAdapters()
	if err != nil {
		return nil, err
	}
	ip, _ := netip.ParseAddr(selector)
	selection := netx.NICSelection{Mode: netx.NICModePinned}
	for _, a := range adapters {
		match := strings.EqualFold(a.ID, selector) || strings.EqualFold(a.Name, selector)
		for _, addr := range a.Addrs {
			match = match || (ip.IsValid() && addr.Addr == ip.Unmap().WithZone(""))
		}
		if match {
			if selection.AdapterID != "" {
				return nil, fmt.Errorf("ambiguous adapter %q; use its GUID", selector)
			}
			selection.AdapterID = a.ID
		}
	}
	if selection.AdapterID == "" {
		return nil, fmt.Errorf("unknown adapter %q", selector)
	}
	for _, addr := range []netip.Addr{ip, local.AddrPort().Addr()} {
		if !addr.IsValid() || addr.IsUnspecified() {
			continue
		}
		addr = addr.Unmap()
		if addr.Is4() {
			selection.IPv4 = addr.String()
		} else {
			selection.IPv6 = addr.String()
		}
	}
	return netx.ResolveNIC(selection)
}

func showRoute(network string, remote netip.AddrPort) {
	conn, err := net.DialUDP(network, nil, net.UDPAddrFromAddrPort(remote))
	if err != nil {
		fmt.Printf("route target=%s error=%q\n", remote, err)
		return
	}
	defer conn.Close()
	ip := conn.LocalAddr().(*net.UDPAddr).AddrPort().Addr().Unmap().WithZone("")
	fmt.Printf("route target=%s source=%s\n", remote, ip)
	adapters, err := netx.ListSessionAdapters()
	if err != nil {
		fmt.Printf("route adapter_lookup_error=%q\n", err)
		return
	}
	for _, a := range adapters {
		for _, addr := range a.Addrs {
			if addr.Addr == ip {
				fmt.Printf("route name=%q guid=%s ifIndex4=%d ifIndex6=%d\n", a.Name, a.ID, a.IfIndex4, a.IfIndex6)
			}
		}
	}
}

func listen(conn *netx.PinnedConn, duration time.Duration, echo bool) error {
	if err := conn.Conn().SetDeadline(time.Now().Add(duration)); err != nil {
		return err
	}
	var probes, echoed, writeErrs int
	defer func() { fmt.Printf("listener probes=%d echoed=%d writeErrs=%d\n", probes, echoed, writeErrs) }()
	buf := make([]byte, 65536)
	for {
		n, from, err := conn.ReadFromPinned(buf)
		if errors.Is(err, os.ErrDeadlineExceeded) {
			return nil
		}
		if err != nil {
			return err
		}
		if !bytes.HasPrefix(buf[:n], []byte(probePrefix)) {
			continue
		}
		probes++
		fmt.Printf("packet utc=%s from=%s bytes=%d probe=%q\n", timestamp(), from, n, buf[:n])
		if echo {
			if _, err := conn.WriteToPinned(buf[:n], from); err != nil {
				writeErrs++
				fmt.Printf("echo from=%s error=%q\n", from, err)
			} else {
				echoed++
			}
		}
	}
}

func send(conn *netx.PinnedConn, remote *net.UDPAddr, count int, timeout, interval time.Duration, payload string) error {
	var token [12]byte
	if _, err := rand.Read(token[:]); err != nil {
		return err
	}
	buf := make([]byte, 65536)
	var rtts []time.Duration
	var sent int
	for seq := 1; seq <= count; seq++ {
		if seq > 1 {
			time.Sleep(interval)
		}
		packet := []byte(fmt.Sprintf("%s%x seq=%d %s", probePrefix, token, seq, payload))
		start := time.Now()
		if err := conn.Conn().SetDeadline(start.Add(timeout)); err != nil {
			return err
		}
		if _, err := conn.WriteToPinned(packet, remote); err != nil {
			fmt.Printf("send utc=%s seq=%d target=%s error=%q\n", timestamp(), seq, remote, err)
			continue
		}
		sent++
		for {
			n, from, err := conn.ReadFromPinned(buf)
			if err != nil {
				fmt.Printf("reply utc=%s seq=%d target=%s error=%q\n", timestamp(), seq, remote, err)
				break
			}
			if from.Port != remote.Port || !from.IP.Equal(remote.IP) || !bytes.Equal(packet, buf[:n]) {
				continue
			}
			rtt := time.Since(start)
			rtts = append(rtts, rtt)
			fmt.Printf("reply utc=%s seq=%d from=%s rtt=%s\n", timestamp(), seq, from, rtt)
			break
		}
	}
	loss := "n/a"
	if sent > 0 {
		loss = fmt.Sprintf("%.1f%%", 100*float64(sent-len(rtts))/float64(sent))
	}
	sort.Slice(rtts, func(i, j int) bool { return rtts[i] < rtts[j] })
	fmt.Printf("result target=%s attempted=%d sent=%d sendErrors=%d recv=%d loss=%s rttMin=%s rttP50=%s rttP95=%s rttMax=%s\n",
		remote, count, sent, count-sent, len(rtts), loss, percentile(rtts, 0), percentile(rtts, 50), percentile(rtts, 95), percentile(rtts, 100))
	if len(rtts) == 0 {
		return fmt.Errorf("no verified replies (%d sent, %d write errors)", sent, count-sent)
	}
	return nil
}

func percentile(samples []time.Duration, pct int) string {
	if len(samples) == 0 {
		return "n/a"
	}
	index := max(0, (len(samples)*pct+99)/100-1)
	return strconv.FormatFloat(float64(samples[index])/float64(time.Millisecond), 'f', 3, 64) + "ms"
}

func timestamp() string { return time.Now().UTC().Format(time.RFC3339Nano) }
