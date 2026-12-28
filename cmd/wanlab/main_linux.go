// Linux-only acceptance tool. Bind exclusively to the CivLink2 interface.
// Synthetic, fixed size packets. No game client or captured traffic required.
package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"flag"
	"fmt"
	"net"
	"net/netip"
	"os"
	"slices"
	"syscall"
	"time"
)

const game = 62056
const discovery = 62900
const count = 200

var sizes = [...]int{32, 96, 512, 1104, 1280}

func must(e error) {
	if e != nil {
		panic(e)
	}
}
func socket(port int) *net.UDPConn {
	lc := net.ListenConfig{Control: func(_, _ string, c syscall.RawConn) error {
		var e error
		err := c.Control(func(fd uintptr) {
			e = syscall.SetsockoptString(int(fd), syscall.SOL_SOCKET, syscall.SO_BINDTODEVICE, "CivLink2")
			if e == nil {
				e = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_BROADCAST, 1)
			}
		})
		if err != nil {
			return err
		}
		return e
	}}
	c, e := lc.ListenPacket(context.Background(), "udp4", fmt.Sprintf(":%d", port))
	must(e)
	return c.(*net.UDPConn)
}
func frame(kind byte, seq, n int) []byte {
	b := bytes.Repeat([]byte{byte(seq % 251)}, n)
	copy(b, "CLAB2")
	b[5] = kind
	binary.BigEndian.PutUint32(b[6:10], uint32(seq))
	return b
}
func send(c *net.UDPConn, to netip.AddrPort, b []byte) { _, e := c.WriteToUDPAddrPort(b, to); must(e) }
func host(peer netip.Addr) {
	lobby := socket(discovery)
	defer lobby.Close()
	session := socket(game)
	defer session.Close()
	fmt.Println("READY")
	until := time.Now().Add(52 * time.Second)
	go func() {
		var b [1400]byte
		lobby.SetReadDeadline(until)
		for {
			n, from, e := lobby.ReadFromUDPAddrPort(b[:])
			if e != nil {
				return
			}
			if n != 96 || from.Addr() != peer {
				continue
			}
			seq := int(binary.BigEndian.Uint32(b[6:10]))
			if seq < 6 && bytes.Equal(b[:n], frame('d', seq, 96)) {
				send(lobby, from, frame('l', seq, 1104))
			}
		}
	}()
	session.SetReadDeadline(until)
	var b [1400]byte
	total := 0
	for {
		n, from, e := session.ReadFromUDPAddrPort(b[:])
		if e != nil {
			break
		}
		if from.Addr() != peer || from.Port() != game || n < 10 {
			continue
		}
		seq := int(binary.BigEndian.Uint32(b[6:10]))
		if seq == count && bytes.Equal(b[:n], frame('x', count, 32)) {
			break
		}
		if seq < count && bytes.Equal(b[:n], frame('q', seq, size(seq))) {
			send(session, from, frame('a', seq, n))
			total++
		}
	}
	fmt.Printf("host replies=%d\n", total)
}
func size(i int) int { return sizes[i%len(sizes)] }
func client(peer netip.Addr) bool {
	lobby := socket(0)
	defer lobby.Close()
	session := socket(game)
	defer session.Close()
	var b [1400]byte
	found := [2]int{}
	for j, s := range []string{"10.216.73.255", "255.255.255.255"} {
		for i := 0; i < 3; i++ {
			seq := 3*j + i
			send(lobby, netip.AddrPortFrom(netip.MustParseAddr(s), discovery), frame('d', seq, 96))
			lobby.SetReadDeadline(time.Now().Add(1200 * time.Millisecond))
			for {
				n, from, e := lobby.ReadFromUDPAddrPort(b[:])
				if e != nil {
					break
				}
				if from == netip.AddrPortFrom(peer, discovery) && bytes.Equal(b[:n], frame('l', seq, 1104)) {
					found[j]++
					break
				}
			}
		}
	}
	fmt.Printf("lobby directed=%d/3 limited=%d/3\n", found[0], found[1])
	dest := netip.AddrPortFrom(peer, game)
	var ts [count]time.Time
	var seen [count]bool
	var rtts []time.Duration
	dup, corrupt, payloadBytes := 0, 0, 6*96+32
	var receivedBySize [len(sizes)]int
	for i := 0; i < count; i++ {
		ts[i] = time.Now()
		send(session, dest, frame('q', i, size(i)))
		payloadBytes += size(i)
		deadline := ts[i].Add(50 * time.Millisecond)
		if i == count-1 {
			deadline = ts[i].Add(2500 * time.Millisecond)
		}
		session.SetReadDeadline(deadline)
		for {
			n, from, e := session.ReadFromUDPAddrPort(b[:])
			if e != nil {
				break
			}
			if from != dest || n < 10 {
				continue
			}
			j := int(binary.BigEndian.Uint32(b[6:10]))
			if j > i || !bytes.Equal(b[:n], frame('a', j, size(j))) {
				corrupt++
				continue
			}
			if seen[j] {
				dup++
				continue
			}
			seen[j] = true
			receivedBySize[j%len(sizes)]++
			rtts = append(rtts, time.Since(ts[j]))
		}
	}
	send(session, dest, frame('x', count, 32))
	slices.Sort(rtts)
	n := len(rtts)
	fmt.Printf("session=%d/%d large=%d/40 duplicates=%d corrupt=%d", n, count, receivedBySize[len(sizes)-1], dup, corrupt)
	if n > 0 {
		fmt.Printf(" p50=%v p95=%v max=%v", rtts[(n-1)/2], rtts[(n*95+99)/100-1], rtts[n-1])
	}
	fmt.Printf(" lost=%d retransmits=0 payload_bytes_sent=%d\n", count-n, payloadBytes)
	for i, size := range sizes {
		fmt.Printf("payload_size=%d replies=%d/%d\n", size, receivedBySize[i], count/len(sizes))
	}
	return found[0] > 0 && found[1] > 0 && n == count && dup == 0 && corrupt == 0
}
func main() {
	p2p := flag.Bool("p2p", false, "experimental EasyTier P2P switch (default off; baseline is pure QUIC relay)")
	ipv6 := flag.Bool("ipv6", false, "experimental IPv6 flag: also use IPv6 candidates (requires -p2p; default off)")
	sym := flag.Bool("sym", false, "experimental symmetric-NAT punch (requires -p2p; off by default)")
	stun := flag.String("stun", "", "comma-separated STUN servers for the experimental P2P mode")
	flag.Parse()
	fmt.Printf("start=%s\n", time.Now().UTC().Format(time.RFC3339Nano))
	args := flag.Args()
	if len(args) != 2 {
		panic("wanlab [-p2p] [-ipv6] [-sym] [-stun a:3478,b:3478] host|client 1|2 (remote seat)")
	}
	if args[1] != "1" && args[1] != "2" {
		panic("invalid seat")
	}
	// The lab keeps the same profile gate as the client: -ipv6 only matters
	// when the experimental P2P switch is on, so the pure relay baseline stays
	// byte-for-byte identical unless -p2p is passed.
	if (*ipv6 || *sym || *stun != "") && !*p2p {
		fmt.Fprintln(os.Stderr, "note: -ipv6/-sym/-stun ignored without -p2p (baseline keeps --disable-ipv6 true, --disable-sym-hole-punching true, --stun-servers empty)")
	}
	fmt.Printf("profile: p2p=%v ipv6=%v sym=%v stun=%q\n", *p2p, *ipv6, *sym, *stun)
	peer := netip.MustParseAddr("10.216.73." + args[1])
	if args[0] == "host" {
		host(peer)
	} else if args[0] != "client" {
		panic("role must be host or client")
	} else if !client(peer) {
		fmt.Printf("end=%s\n", time.Now().UTC().Format(time.RFC3339Nano))
		os.Exit(1)
	}
	fmt.Printf("end=%s\n", time.Now().UTC().Format(time.RFC3339Nano))
}
