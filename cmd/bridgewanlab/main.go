// bridgewanlab exercises ICV6 simulators across distinct machines.
package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"flag"
	"fmt"
	"net"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"civlink/core/bridge"
	"civlink/core/bridge/simdll"
)

const (
	roomTag   = "CivLink WAN lab"
	lobbyBase = bridge.DefaultDiscPortBase
)

type options struct {
	role, relay, stun, direct, wanBind string
	room                               uint64
	samples, guests                    int
	lifetime                           time.Duration
	requireDirect                      bool
}

func main() {
	var o options
	flag.StringVar(&o.role, "role", "", "host or guest")
	flag.StringVar(&o.relay, "relay", "", "CVLR relay IPv4 host:port")
	flag.StringVar(&o.stun, "stun", "", "STUN host:port; enables Bridge hole punching")
	flag.StringVar(&o.direct, "direct", "", "ICV6 only: host bind address or guest destination")
	flag.StringVar(&o.wanBind, "wan-bind", "0.0.0.0:0", "host Bridge WAN bind address (guests use ephemeral ports)")
	flag.Uint64Var(&o.room, "room", 0, "fresh nonzero uint32 shared by both ends")
	flag.IntVar(&o.samples, "samples", 200, "unretransmitted session samples per guest")
	flag.IntVar(&o.guests, "guests", 2, "number of guest DLLs and Bridges (1 or 2)")
	flag.DurationVar(&o.lifetime, "lifetime", 3*time.Minute, "host time limit")
	flag.BoolVar(&o.requireDirect, "require-direct", false, "require STUN and an established direct route before measuring")
	flag.Parse()
	fmt.Printf("start=%s role=%s room=%d\n", timestamp(), o.role, o.room)
	err := run(o)
	fmt.Printf("end=%s role=%s\n", timestamp(), o.role)
	if err != nil {
		fmt.Fprintln(os.Stderr, "bridgewanlab:", err)
		os.Exit(1)
	}
}

func timestamp() string { return time.Now().UTC().Format(time.RFC3339Nano) }

func run(o options) error {
	if (o.role != "host" && o.role != "guest") || o.room == 0 || o.room > 0xffffffff ||
		o.samples < 1 || o.samples > 20000 || o.guests < 1 || o.guests > 2 || o.lifetime <= 0 {
		return fmt.Errorf("invalid role, room, samples, guests or lifetime")
	}
	if (o.relay == "") == (o.direct == "") || (o.direct != "" && (o.guests != 1 || o.stun != "")) ||
		(o.requireDirect && (o.role != "guest" || o.stun == "")) {
		return fmt.Errorf("select -relay or -direct; -direct requires one guest; -require-direct requires a guest with STUN")
	}
	var token uint64
	if o.relay != "" {
		var err error
		token, err = strconv.ParseUint(strings.TrimSpace(os.Getenv("CIVLINK_RELAY_TOKEN")), 10, 64)
		if err != nil || token == 0 {
			return fmt.Errorf("CIVLINK_RELAY_TOKEN must be a nonzero decimal uint64")
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if o.role == "host" {
		ctx, cancel := context.WithTimeout(ctx, o.lifetime)
		defer cancel()
		return serve(ctx, o, token)
	}
	return measure(ctx, o, token)
}

func (o options) config(role string, token uint64) bridge.BridgeConfig {
	cfg := bridge.DefaultBridgeConfig(role)
	cfg.Room = uint32(o.room)
	cfg.RelayAddr, cfg.RelayToken, cfg.RequireRelay = o.relay, token, true
	cfg.HolePunch = o.stun != ""
	if cfg.HolePunch {
		cfg.STUNServers = []string{o.stun}
	}
	return cfg
}

func startBridge(cfg bridge.BridgeConfig) (*bridge.Bridge, error) {
	b, err := bridge.NewBridge(cfg)
	if err != nil {
		return nil, err
	}
	if err := b.Start(); err != nil {
		return nil, err
	}
	return b, nil
}

func serve(ctx context.Context, o options, token uint64) error {
	bind := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)}
	if o.direct != "" {
		var err error
		bind, err = net.ResolveUDPAddr("udp4", o.direct)
		if err != nil {
			return err
		}
		if bind.Port == 0 {
			return fmt.Errorf("direct host requires an explicit nonzero port")
		}
	}
	host, err := simdll.NewSimHostAt(bind, bridge.ClientDiscPortCount, false, true, roomTag)
	if err != nil {
		return err
	}
	defer host.Close()
	var b *bridge.Bridge
	if o.relay != "" {
		cfg := o.config(bridge.RoleHost, token)
		cfg.WANBind = o.wanBind
		cfg.HostGameTarget = host.GameAddr().String()
		for i, addr := range host.DiscAddrs() {
			cfg.HostDiscTargets[i] = addr.String()
		}
		b, err = startBridge(cfg)
		if err != nil {
			return err
		}
		defer b.Close()
	}
	fmt.Printf("READY game=%s relay=%s stun=%s\n", host.GameAddr(), o.relay, o.stun)
	vips := make(map[int]uint32)
	total, discovery := 0, 0
	for {
		select {
		case <-ctx.Done():
			endpoints, overwrites, _ := host.Snapshot()
			fmt.Printf("host echoes=%d discovery_requests=%d vips=%v routes=%v endpoint_overwrites=%d overflow=%d\n",
				total, discovery, vips, endpoints, overwrites, host.Overflow())
			if b != nil {
				stats := b.Stats()
				fmt.Printf("host bridge_stats=%+v reflexive=%v routes=%v peers=%+v\n",
					stats, b.ReflexiveAddr(), b.HostPeerLocalEndpoints(), b.PeersSnapshot())
				if err := checkEndpoints(endpoints, b.HostPeerLocalEndpoints(), o.guests); err != nil {
					return err
				}
				if overwrites != 0 {
					return fmt.Errorf("simulated host peer endpoints changed during the Bridge experiment")
				}
				if discovery != o.guests*bridge.ClientDiscPortCount {
					return fmt.Errorf("host discovery request count differs from expectations")
				}
				if o.stun == "" && (stats.SentRelayData == 0 || stats.SentDirectData != 0) {
					return fmt.Errorf("host Bridge did not use the expected relay-only path")
				}
			}
			if len(vips) != o.guests || total != o.samples*o.guests || host.Overflow() != 0 {
				return fmt.Errorf("host sample or guest counts differ from expectations")
			}
			return nil
		case <-host.LobbyInbox:
			discovery++
		case d := <-host.GameInbox:
			kind, guest, seq, ok := parsePayload(d.Data, o, o.samples)
			if !ok || d.FromVIP == 0 {
				continue
			}
			if kind == 'F' {
				if old, exists := vips[guest]; exists && old != d.FromVIP {
					return fmt.Errorf("guest %d changed simulated VIP", guest)
				}
				vips[guest] = d.FromVIP
				if len(vips) == o.guests {
					for id, vip := range vips {
						if err := host.HostSendTo(vip, bridge.DefaultGamePort, payload(o, 'B', id, 0)); err != nil {
							return err
						}
					}
				}
				continue
			}
			if kind != 'Q' || vips[guest] != d.FromVIP {
				continue
			}
			if err := host.HostSendTo(d.FromVIP, bridge.DefaultGamePort, payload(o, 'A', guest, seq)); err != nil {
				return err
			}
			total++
		}
	}
}

func checkEndpoints(sim map[uint32]string, routes map[uint32]string, guests int) error {
	seen := make(map[string]bool)
	if len(sim) != guests || len(routes) != guests {
		return fmt.Errorf("host route counts differ from guest count")
	}
	for _, endpoint := range routes {
		addr, err := net.ResolveUDPAddr("udp4", endpoint)
		if err != nil || !addr.IP.IsLoopback() || bridge.IsReservedLocalPort(uint16(addr.Port)) || seen[endpoint] {
			return fmt.Errorf("host Bridge endpoint is not isolated: %s", endpoint)
		}
		seen[endpoint] = true
	}
	for _, endpoint := range sim {
		if !seen[endpoint] {
			return fmt.Errorf("simulated guest endpoint does not match a Bridge route: %s", endpoint)
		}
		delete(seen, endpoint)
	}
	return nil
}

func payload(o options, kind byte, guest, seq int) []byte {
	n := 32
	if kind == 'Q' || kind == 'A' {
		n = [...]int{32, 96, 512, 1104, 1280}[seq%5]
	}
	buf := bytes.Repeat([]byte{byte(seq % 251)}, n)
	copy(buf, "ICLAB")
	buf[5], buf[6] = kind, byte(guest)
	binary.BigEndian.PutUint32(buf[7:11], uint32(o.room))
	binary.BigEndian.PutUint32(buf[11:15], uint32(seq))
	return buf
}

func parsePayload(buf []byte, o options, limit int) (kind byte, guest, seq int, ok bool) {
	if len(buf) < 32 || string(buf[:5]) != "ICLAB" {
		return
	}
	kind, guest, seq = buf[5], int(buf[6]), int(binary.BigEndian.Uint32(buf[11:15]))
	if guest < 1 || guest > o.guests || seq < 0 || seq >= limit ||
		(kind != 'Q' && kind != 'A' && kind != 'B' && kind != 'F') {
		return
	}
	ok = bytes.Equal(buf, payload(o, kind, guest, seq))
	return
}
