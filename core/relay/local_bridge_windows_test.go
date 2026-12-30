//go:build windows

package relay

// End-to-end test of the ICRL local transport wired to a real relay.Client and a
// local test relay server (loopback only, no public network). A fake DLL pipe
// client drives the handshake and exchanges ICV6 datagrams with a peer.

import (
	"context"
	"encoding/binary"
	"os"
	"testing"
	"time"
)

// TestBridgeEndToEnd runs host and guest bridges against a loopback relay and
// verifies ICV6 datagrams flow host<->guest through the pipes.
func TestBridgeEndToEnd(t *testing.T) {
	server, endpoint := listenTest(t, ServerConfig{RoomCapacity: 4})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// Host: create a room via a real client.
	hostClient, room := createTest(t, ctx, endpoint, server.cfg.Admin)
	hostState := hostClient.Snapshot()

	// Host transport + bridge.
	hostParams, err := NewSessionParams(1, uint32(os.Getpid()))
	if err != nil {
		t.Fatal(err)
	}
	hostTr, err := OpenLocalTransport(LocalTransportConfig{GamePID: uint32(os.Getpid()), Params: hostParams})
	if err != nil {
		t.Fatal(err)
	}
	defer hostTr.Close()
	hostBridge := NewBridge(hostTr)
	hostBridge.SetClient(hostClient, hostState.PeerID, hostState.HostPeerID)
	hostCtx, hostCancel := context.WithCancel(ctx)
	defer hostCancel()
	done := make(chan error, 1)
	go func() { done <- hostBridge.Start(hostCtx) }()

	hostDLL := dialPipe(t, hostParams.Pipe)
	hostDLL.send(t, ICRLFrame{Kind: ICRLHello, Generation: hostParams.Generation, Payload: hostParams.Nonce[:]})
	if got := hostDLL.recv(t); got.Kind != ICRLReady {
		t.Fatalf("host expected Ready, got kind %d", got.Kind)
	}

	// Guest: join the room.
	guestClient, guestState := joinTest(t, ctx, endpoint, room)
	guestParams, err := NewSessionParams(1, uint32(os.Getpid()))
	if err != nil {
		t.Fatal(err)
	}
	guestTr, err := OpenLocalTransport(LocalTransportConfig{GamePID: uint32(os.Getpid()), Params: guestParams})
	if err != nil {
		t.Fatal(err)
	}
	defer guestTr.Close()
	guestBridge := NewBridge(guestTr)
	guestBridge.SetClient(guestClient, guestState.PeerID, guestState.HostPeerID)
	guestCtx, guestCancel := context.WithCancel(ctx)
	defer guestCancel()
	go func() { _ = guestBridge.Start(guestCtx) }()

	guestDLL := dialPipe(t, guestParams.Pipe)
	defer guestDLL.close()
	guestDLL.send(t, ICRLFrame{Kind: ICRLHello, Generation: guestParams.Generation, Payload: guestParams.Nonce[:]})
	if got := guestDLL.recv(t); got.Kind != ICRLReady {
		t.Fatalf("guest expected Ready, got kind %d", got.Kind)
	}

	// Guest -> Host: guest DLL sends a Data frame to the host peer; the host DLL
	// must receive it with peer = guest peer.
	payload := []byte("hello-from-guest")
	guestDLL.send(t, ICRLFrame{Kind: ICRLData, Channel: 0, Generation: guestParams.Generation, Peer: hostState.PeerID, Payload: payload})
	got := hostDLL.recv(t)
	if got.Kind != ICRLData || got.Channel != 0 || got.Peer != guestState.PeerID || string(got.Payload) != string(payload) {
		t.Fatalf("host did not receive guest datagram: %+v", got)
	}

	// Host -> Guest: host DLL sends a Data frame to the guest peer.
	reply := []byte("hello-from-host")
	hostDLL.send(t, ICRLFrame{Kind: ICRLData, Channel: 0, Generation: hostParams.Generation, Peer: guestState.PeerID, Payload: reply})
	got = guestDLL.recv(t)
	if got.Kind != ICRLData || got.Peer != hostState.PeerID || string(got.Payload) != string(reply) {
		t.Fatalf("guest did not receive host datagram: %+v", got)
	}

	// Discovery channel 2 (index 1) round-trips too.
	disc := []byte("discovery")
	guestDLL.send(t, ICRLFrame{Kind: ICRLData, Channel: 2, Generation: guestParams.Generation, Peer: hostState.PeerID, Payload: disc})
	got = hostDLL.recv(t)
	if got.Channel != 2 || string(got.Payload) != string(disc) {
		t.Fatalf("discovery channel not preserved: %+v", got)
	}
	hostDLL.close()
	select {
	case err := <-done:
		if err == nil || !hostClient.Snapshot().Connected {
			t.Fatal("pipe failure must stop all pumps independently of WAN")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("bridge still running")
	}
}

// TestBridgePeerGone verifies a PeerGone event from the relay is forwarded to
// the host DLL as an ICRLPeerGone frame.
func TestBridgePeerGone(t *testing.T) {
	server, endpoint := listenTest(t, ServerConfig{RoomCapacity: 4})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	hostClient, room := createTest(t, ctx, endpoint, server.cfg.Admin)
	hostState := hostClient.Snapshot()

	hostParams, err := NewSessionParams(2, uint32(os.Getpid()))
	if err != nil {
		t.Fatal(err)
	}
	hostTr, err := OpenLocalTransport(LocalTransportConfig{GamePID: uint32(os.Getpid()), Params: hostParams})
	if err != nil {
		t.Fatal(err)
	}
	defer hostTr.Close()
	b := NewBridge(hostTr)
	b.SetClient(hostClient, hostState.PeerID, hostState.HostPeerID)
	bctx, bcancel := context.WithCancel(ctx)
	defer bcancel()
	go func() { _ = b.Start(bctx) }()
	hostDLL := dialPipe(t, hostParams.Pipe)
	defer hostDLL.close()
	hostDLL.send(t, ICRLFrame{Kind: ICRLHello, Generation: hostParams.Generation, Payload: hostParams.Nonce[:]})
	if got := hostDLL.recv(t); got.Kind != ICRLReady {
		t.Fatalf("expected Ready, got %d", got.Kind)
	}

	// A guest joins then leaves; the server notifies the host with PeerGone.
	guest, guestState := joinTest(t, ctx, endpoint, room)
	if err := guest.Leave(); err != nil {
		t.Fatalf("guest leave: %v", err)
	}
	got := hostDLL.recv(t)
	if got.Kind != ICRLPeerGone || binary.BigEndian.Uint32(got.Payload) != guestState.PeerID {
		t.Fatalf("expected PeerGone for %d, got %+v", guestState.PeerID, got)
	}
}
