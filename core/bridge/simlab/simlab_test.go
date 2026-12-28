package simlab

import (
	"testing"

	"civlink/core/bridge"
)

func TestSimLabP2PAndRelayCutover(t *testing.T) {
	r, err := Run(Options{HolePunch: true, Guests: 3, Rounds: 2})
	for _, c := range r.Checks {
		t.Log(c)
	}
	t.Log(r.Summary())
	if err != nil {
		t.Fatal(err)
	}
	if !r.P2PReady || !r.STUNReflexiveOK || r.HPEPChanges != 0 || r.HostEPPortsDistinct != 3 {
		t.Fatalf("unexpected P2P/hp->ep summary: %+v", r)
	}
	if r.UnicastGuestPairs != 6 || !r.BroadcastEachOnce || !r.OversizeRejectedOK || !r.Boundary4116OK ||
		!r.DiscoveryOK || r.DiscoveryReplies != 3*bridge.ClientDiscPortCount {
		t.Fatalf("unexpected matrix summary: %+v", r)
	}
	if !r.RelayCutoverTested || !r.PostCutoverUnicastOK || !r.PostCutoverBroadcastOK || r.PostCutoverSentRelayDelta != 0 || r.PostCutoverSentDirectDelta == 0 {
		t.Fatalf("relay cutover check failed: %+v", r)
	}
}

func TestSimLabRelayOnlyFallback(t *testing.T) {
	r, err := Run(Options{HolePunch: false, Guests: 3, Rounds: 2, DataPort: 46310, DiscPortBase: 46320})
	for _, c := range r.Checks {
		t.Log(c)
	}
	t.Log(r.Summary())
	if err != nil {
		t.Fatal(err)
	}
	if r.P2PReady || r.HostEPPortsDistinct != 3 || r.HPEPChanges != 0 || r.UnicastGuestPairs != 6 || !r.BroadcastEachOnce {
		t.Fatalf("unexpected relay-only summary: %+v", r)
	}
	if !r.DiscoveryOK || r.DiscoveryReplies != 3*bridge.ClientDiscPortCount {
		t.Fatalf("discovery on custom Bridge ports failed: %+v", r)
	}
}

func TestSimLabRejectsNonLoopbackRelay(t *testing.T) {
	if _, err := Run(Options{LocalRelayBind: "8.8.8.8:34800"}); err == nil {
		t.Fatal("expected non-loopback LocalRelayBind to be rejected")
	}
}
