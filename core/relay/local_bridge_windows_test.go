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

// TestBridgeSurvivesSendQueueCongestion is the P1-2 acceptance: a DLL that
// stops reading long enough to fill the host's small send queue must not tear
// the bridge down. Data is shed and counted, the bridge stays up, and
// forwarding recovers once the reader drains.
func TestBridgeSurvivesSendQueueCongestion(t *testing.T) {
	server, endpoint := listenTest(t, ServerConfig{RoomCapacity: 4})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	hostClient, room := createTest(t, ctx, endpoint, server.cfg.Admin)
	hostState := hostClient.Snapshot()

	hostParams, err := NewSessionParams(7, uint32(os.Getpid()))
	if err != nil {
		t.Fatal(err)
	}
	hostTr, err := OpenLocalTransport(LocalTransportConfig{GamePID: uint32(os.Getpid()), Params: hostParams, QueueFrames: 8})
	if err != nil {
		t.Fatal(err)
	}
	defer hostTr.Close()
	hostBridge := NewBridge(hostTr)
	hostBridge.SetClient(hostClient, hostState.PeerID, hostState.HostPeerID)
	hostCtx, hostCancel := context.WithCancel(ctx)
	defer hostCancel()
	bridgeDone := make(chan error, 1)
	go func() { bridgeDone <- hostBridge.Start(hostCtx) }()

	hostDLL := dialPipe(t, hostParams.Pipe)
	defer hostDLL.close()
	hostDLL.send(t, ICRLFrame{Kind: ICRLHello, Generation: hostParams.Generation, Payload: hostParams.Nonce[:]})
	if got := hostDLL.recv(t); got.Kind != ICRLReady {
		t.Fatalf("expected Ready, got kind %d", got.Kind)
	}

	guestClient, guestState := joinTest(t, ctx, endpoint, room)
	guestParams, err := NewSessionParams(8, uint32(os.Getpid()))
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

	// The host DLL now stops reading. Send a burst far larger than the pipe
	// buffer (~64 KiB) plus the 8-frame queue from the guest so the host's
	// pumpToDLL it hits congestion.
	burst := make([]byte, ICRLMaxData)
	for i := range burst {
		burst[i] = byte(i)
	}
	for i := 0; i < 120; i++ {
		guestDLL.send(t, ICRLFrame{Kind: ICRLData, Channel: 0, Generation: guestParams.Generation, Peer: hostState.PeerID, Payload: burst})
	}
	// The bridge must still be running despite queued/failed sends.
	select {
	case err := <-bridgeDone:
		t.Fatalf("bridge exited on congestion: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	waitFor(t, func() bool { return hostTr.Stats().DroppedFrames > 0 || len(hostTr.sendQ) >= cap(hostTr.sendQ)-hostTr.controlReserve })

	// The host DLL resumes reading until it sees a marker datagram sent
	// after the congestion. Frames may be shed, so search for the marker.
	marker := []byte("after-congestion-marker")
	readDone := make(chan error, 1)
	go func() {
		for {
			hdr := make([]byte, ICRLHeaderSize)
			if err := readFullErr(hostDLL.h, hdr); err != nil {
				readDone <- err
				return
			}
			f, err := DecodeICRLHeader(hdr)
			if err != nil {
				readDone <- err
				return
			}
			if len(f.Payload) > 0 {
				if err := readFullErr(hostDLL.h, f.Payload); err != nil {
					readDone <- err
					return
				}
			}
			if f.Kind == ICRLData && string(f.Payload) == string(marker) {
				readDone <- nil
				return
			}
		}
	}()
	// Keep sending the marker periodically until the reader sees it.
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	sendCtx, sendCancel := context.WithTimeout(ctx, 15*time.Second)
	defer sendCancel()
loop:
	for {
		select {
		case err := <-readDone:
			if err != nil {
				t.Fatalf("host DLL read: %v", err)
			}
			break loop
		case <-ticker.C:
			guestDLL.send(t, ICRLFrame{Kind: ICRLData, Channel: 0, Generation: guestParams.Generation, Peer: hostState.PeerID, Payload: marker})
		case <-sendCtx.Done():
			t.Fatal("no recovery after send-queue congestion: marker never arrived")
		}
	}
	if s := hostTr.Stats(); !s.Connected {
		t.Fatalf("host session ended after congestion: %+v", s)
	}
	// Shut down cleanly and confirm the bridge stops on bridge cancel.
	hostCancel()
	select {
	case <-bridgeDone:
	case <-time.After(3 * time.Second):
		t.Fatal("bridge did not stop")
	}
}
