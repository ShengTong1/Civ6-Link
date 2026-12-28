package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"sort"
	"strings"
	"time"

	"civlink/core/bridge"
	"civlink/core/bridge/simdll"
)

type guest struct {
	id        int
	sim       *simdll.SimClient
	link      *bridge.Bridge
	discovery int
}

func measure(ctx context.Context, o options, token uint64) error {
	guests := make([]*guest, 0, o.guests)
	for id := 1; id <= o.guests; id++ {
		g, err := startGuest(o, token, id)
		if err != nil {
			return err
		}
		defer g.close()
		guests = append(guests, g)
		if err := g.sim.Join(6 * time.Second); err != nil {
			return fmt.Errorf("guest %d: %w", id, err)
		}
		if g.link != nil {
			if err := g.discover(ctx); err != nil {
				return err
			}
		}
	}
	if o.requireDirect {
		wait, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		for _, g := range guests {
			if err := g.waitDirect(wait); err != nil {
				return err
			}
		}
	}
	for _, g := range guests {
		if err := g.sim.SendTo(simdll.HostVIP, payload(o, 'F', g.id, 0)); err != nil {
			return err
		}
	}
	for _, g := range guests {
		if err := g.expectBroadcast(ctx, o); err != nil {
			return err
		}
	}
	fmt.Printf("MEASURE start=%s samples_per_guest=%d interval_ms=50\n", timestamp(), o.samples)
	results := make(chan error, len(guests))
	for _, g := range guests {
		go func(g *guest) { results <- g.measure(ctx, o) }(g)
	}
	var result error
	for range guests {
		result = errors.Join(result, <-results)
	}
	return result
}

func startGuest(o options, token uint64, id int) (*guest, error) {
	g := &guest{id: id}
	target := o.direct
	var bridgeDisc uint16
	bindIP := net.IPv4zero
	if o.relay != "" {
		bindIP = net.IPv4(127, 0, 0, 1)
		cfg := o.config(bridge.RoleClient, token)
		cfg.DataPort += uint16(10 * (id - 1))
		cfg.DiscPortBase += uint16(10 * (id - 1))
		b, err := startBridge(cfg)
		if err != nil {
			return nil, err
		}
		g.link = b
		var endpoints []string
		for _, addr := range append(b.DiscLocalAddrs(), b.DataLocalAddr()) {
			if !addr.IP.IsLoopback() || bridge.IsReservedLocalPort(uint16(addr.Port)) {
				g.close()
				return nil, fmt.Errorf("guest %d endpoint is not isolated: %s", id, addr)
			}
			endpoints = append(endpoints, addr.String())
		}
		target, bridgeDisc = b.DataLocalAddr().String(), cfg.DiscPortBase
		fmt.Printf("guest=%d isolated_loopback=%s wan=%s\n", id, strings.Join(endpoints, ","), b.WANLocalAddr())
	}
	var err error
	g.sim, err = simdll.NewSimClientAt(target, lobbyBase, bridgeDisc, false, bindIP)
	if err != nil {
		g.close()
		return nil, err
	}
	return g, nil
}

func (g *guest) close() {
	if g.sim != nil {
		g.sim.Close()
	}
	if g.link != nil {
		g.link.Close()
	}
}

func (g *guest) discover(ctx context.Context) error {
	want := append(append([]byte(nil), simdll.LobbyResp[:]...), roomTag...)
	for i := 0; i < bridge.ClientDiscPortCount; i++ {
		port := lobbyBase + uint16(i)
		if err := g.sim.Discover(port); err != nil {
			return err
		}
		select {
		case d := <-g.sim.DiscInbox:
			if d.FromVIP != simdll.HostVIP || d.SrcPort != port || int(d.GamePort) != g.link.DataLocalAddr().Port || !bytes.Equal(d.Data, want) {
				return fmt.Errorf("guest %d discovery reply did not match channel %d", g.id, port)
			}
			g.discovery++
		case <-time.After(3 * time.Second):
			return fmt.Errorf("guest %d discovery timed out on channel %d", g.id, port)
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (g *guest) waitDirect(ctx context.Context) error {
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		for _, p := range g.link.PeersSnapshot() {
			if p.PeerID == bridge.DefaultHostPeerID && p.DirectReady && g.link.ReflexiveAddr() != nil {
				fmt.Printf("guest=%d DIRECT_READY=%s reflexive=%v peers=%+v\n",
					g.id, timestamp(), g.link.ReflexiveAddr(), g.link.PeersSnapshot())
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("guest %d direct/STUN readiness: %w (stats=%+v)", g.id, ctx.Err(), g.link.Stats())
		case <-tick.C:
		}
	}
}

func (g *guest) expectBroadcast(ctx context.Context, o options) error {
	select {
	case d := <-g.sim.AppInbox:
		if d.FromVIP == simdll.HostVIP && bytes.Equal(d.Data, payload(o, 'B', g.id, 0)) {
			fmt.Printf("guest=%d vip=%08x discovery=%d host_fanout=1\n", g.id, g.sim.VIP(), g.discovery)
			return nil
		}
		return fmt.Errorf("guest %d incorrect host fanout payload or source", g.id)
	case <-time.After(3 * time.Second):
		return fmt.Errorf("guest %d host fanout timed out", g.id)
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (g *guest) measure(ctx context.Context, o options) error {
	sent := make([]time.Time, o.samples)
	seen := make([]bool, o.samples)
	var rtts []time.Duration
	bad, duplicates, unexpectedDiscovery, txBytes, rxBytes := 0, 0, 0, 0, 0
	var before bridge.BridgeStats
	if g.link != nil {
		before = g.link.Stats()
	}
	receive := func(until time.Time, sentCount int) error {
		timer := time.NewTimer(time.Until(until))
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-timer.C:
				return nil
			case <-g.sim.DiscInbox:
				unexpectedDiscovery++
			case d := <-g.sim.AppInbox:
				kind, id, seq, ok := parsePayload(d.Data, o, sentCount)
				if !ok || kind != 'A' || id != g.id || d.FromVIP != simdll.HostVIP {
					bad++
					continue
				}
				if seen[seq] {
					duplicates++
					continue
				}
				seen[seq] = true
				rtt := time.Since(sent[seq])
				rtts = append(rtts, rtt)
				rxBytes += len(d.Data)
				fmt.Printf("sample guest=%d seq=%d sent=%s rtt=%v\n", g.id, seq, sent[seq].UTC().Format(time.RFC3339Nano), rtt)
			}
		}
	}
	for seq := range sent {
		q := payload(o, 'Q', g.id, seq)
		sent[seq] = time.Now()
		if err := g.sim.SendTo(simdll.HostVIP, q); err != nil {
			return err
		}
		txBytes += len(q)
		if err := receive(sent[seq].Add(50*time.Millisecond), seq+1); err != nil {
			return err
		}
	}
	if err := receive(time.Now().Add(2500*time.Millisecond), o.samples); err != nil {
		return err
	}
	summary := fmt.Sprintf("guest=%d session=%d/%d lost=%d retransmits=0 duplicate=%d foreign_or_corrupt=%d unexpected_discovery=%d tx_payload_bytes=%d rx_payload_bytes=%d",
		g.id, len(rtts), o.samples, o.samples-len(rtts), duplicates, bad, unexpectedDiscovery, txBytes, rxBytes)
	if len(rtts) > 0 {
		sort.Slice(rtts, func(i, j int) bool { return rtts[i] < rtts[j] })
		n := len(rtts)
		summary += fmt.Sprintf(" p50=%v p95=%v max=%v", rtts[(n-1)/2], rtts[(n*95+99)/100-1], rtts[n-1])
	}
	fmt.Println(summary)
	if g.link != nil {
		after := g.link.Stats()
		direct, relay := after.SentDirectData-before.SentDirectData, after.SentRelayData-before.SentRelayData
		fmt.Printf("guest=%d bridge_stats=%+v measurement_direct_delta=%d measurement_relay_delta=%d reflexive=%v peers=%+v\n",
			g.id, after, direct, relay, g.link.ReflexiveAddr(), g.link.PeersSnapshot())
		if (o.requireDirect && (direct == 0 || relay != 0)) || (o.stun == "" && (relay == 0 || direct != 0)) {
			return fmt.Errorf("guest %d unexpected Bridge data path", g.id)
		}
	}
	if len(rtts) != o.samples || bad != 0 || duplicates != 0 || unexpectedDiscovery != 0 || g.sim.Overflow() != 0 {
		return fmt.Errorf("guest %d session or isolation assertions failed", g.id)
	}
	return nil
}
