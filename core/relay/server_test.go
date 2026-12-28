package relay

import (
	"bytes"
	"civlink/core/icv6frame"
	"context"
	"errors"
	"testing"
	"time"
)

func listenTest(t *testing.T, cfg ServerConfig) (*Server, string) {
	t.Helper()
	s := newTestServer(t, cfg)
	listener, err := s.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(listener.Close)
	return s, listener.LocalAddr().String()
}

func dialTest(t *testing.T, endpoint string, admin Credential) *Client {
	t.Helper()
	c, err := Dial(context.Background(), ClientConfig{
		Endpoint: endpoint, Admin: admin, Heartbeat: 100 * time.Millisecond, ReconnectAfter: 350 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c
}

func createTest(t *testing.T, ctx context.Context, endpoint string, admin Credential) (*Client, Session) {
	t.Helper()
	client := dialTest(t, endpoint, admin)
	room, err := client.CreateRoom(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return client, room
}

func joinTest(t *testing.T, ctx context.Context, endpoint string, room Session) (*Client, Session) {
	t.Helper()
	client := dialTest(t, endpoint, Credential{})
	state, err := client.JoinRoom(ctx, room.Invitation("test", endpoint))
	if err != nil {
		t.Fatal(err)
	}
	return client, state
}

func waitFor(t *testing.T, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if check() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("condition remained false")
}

func TestCloudRoundTripBoundary(t *testing.T) {
	s, endpoint := listenTest(t, ServerConfig{RoomCapacity: 4})
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	host, room := createTest(t, ctx, endpoint, s.cfg.Admin)
	a, alice := joinTest(t, ctx, endpoint, room)
	b, bob := joinTest(t, ctx, endpoint, room)
	_, carol := joinTest(t, ctx, endpoint, room)
	otherHost, otherRoom := createTest(t, ctx, endpoint, s.cfg.Admin)
	otherGuest, otherState := joinTest(t, ctx, endpoint, otherRoom)
	wantIDs := map[uint32]bool{room.PeerID: true, alice.PeerID: true, bob.PeerID: true, carol.PeerID: true}
	if len(wantIDs) != 4 || otherState.PeerID != alice.PeerID || room.RoomID == otherRoom.RoomID {
		t.Fatal("expected independent peer namespaces")
	}
	for _, size := range []int{1, 1135, 1136, 1137, 1200, 4096, 4116} {
		data := make([]byte, size)
		for i := range data {
			data[i] = byte(i*31 + size)
		}
		if err := a.SendICV6(room.PeerID, 0, data); err != nil {
			t.Fatal(err)
		}
		msg, err := host.RecvICV6(ctx)
		if err != nil || msg.SrcPeer != alice.PeerID || msg.Channel != 0 || !bytes.Equal(data, msg.Payload) {
			t.Fatalf("uplink %d bytes: %v", size, err)
		}
		if err := host.SendICV6(bob.PeerID, 4, data); err != nil {
			t.Fatal(err)
		}
		msg, err = b.RecvICV6(ctx)
		if err != nil || msg.SrcPeer != room.PeerID || msg.Channel != 4 || !bytes.Equal(data, msg.Payload) {
			t.Fatalf("downlink %d bytes: %v", size, err)
		}
	}
	if err := a.SendICV6(room.PeerID, 0, make([]byte, 4117)); !errors.Is(err, icv6frame.ErrPayloadTooLarge) {
		t.Fatalf("oversize ICV6 accepted: %v", err)
	}
	if err := a.SendICV6(bob.PeerID, 0, []byte{1}); !errors.Is(err, CodeInvalid) {
		t.Fatalf("guest-to-guest not rejected: %v", err)
	}
	// The same numeric peer ID in the second room receives only its own room's data.
	brief, stop := context.WithTimeout(ctx, 80*time.Millisecond)
	defer stop()
	if _, err := otherGuest.RecvICV6(brief); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("cross-room delivery: %v", err)
	}
	if err := otherHost.SendICV6(otherState.PeerID, 0, []byte{99}); err != nil {
		t.Fatal(err)
	}
	if msg, err := otherGuest.RecvICV6(ctx); err != nil || !bytes.Equal(msg.Payload, []byte{99}) {
		t.Fatalf("other room: %v", err)
	}
	extra := dialTest(t, endpoint, Credential{})
	if _, err := extra.JoinRoom(ctx, room.Invitation("test", endpoint)); !errors.Is(err, CodeRoomFull) {
		t.Fatalf("room full: %v", err)
	}
	if got := s.Snapshot(); got.Rooms != 2 || got.Members != 6 || got.Forwarded != 31 || got.ForwardedBytes == 0 {
		t.Fatalf("forwarding statistics: %+v", got)
	}
}

func TestCloudReconnectAndClose(t *testing.T) {
	s, endpoint := listenTest(t, ServerConfig{})
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	host, room := createTest(t, ctx, endpoint, s.cfg.Admin)
	guest, initial := joinTest(t, ctx, endpoint, room)
	// A socket failure forces a fresh UDP association with the same peer.
	guest.mu.Lock()
	oldSocket := guest.socket
	oldSocket.Close()
	guest.mu.Unlock()
	waitFor(t, func() bool { return guest.Snapshot().Generation == initial.Generation+1 })
	if stats := guest.Snapshot(); !stats.Connected || stats.PeerID != initial.PeerID || stats.Reconnected != 1 {
		t.Fatalf("client reconnect state: %+v", stats)
	}
	if err := guest.SendICV6(room.PeerID, 1, []byte("after resume")); err != nil {
		t.Fatal(err)
	}
	if msg, err := host.RecvICV6(ctx); err != nil || msg.SrcPeer != initial.PeerID || string(msg.Payload) != "after resume" {
		t.Fatalf("message after resume: %v", err)
	}
	newRoom, err := host.RotateInvite(ctx)
	if err != nil || newRoom.JoinCapability == room.JoinCapability {
		t.Fatalf("rotate invitation: %v", err)
	}
	newClient := dialTest(t, endpoint, Credential{})
	if _, err := newClient.JoinRoom(ctx, room.Invitation("test", endpoint)); !errors.Is(err, CodeUnauthorized) {
		t.Fatalf("old invite: %v", err)
	}
	newGuest, _ := joinTest(t, ctx, endpoint, newRoom)
	if err := guest.Leave(); err != nil {
		t.Fatal(err)
	}
	select {
	case peer := <-host.PeerGone():
		if peer != initial.PeerID {
			t.Fatal("wrong departed peer")
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := host.EndRoom(); err != nil {
		t.Fatal(err)
	}
	if _, err := newGuest.RecvICV6(ctx); !errors.Is(err, CodeExpired) {
		t.Fatalf("guest not notified of room closure: %v", err)
	}
	waitFor(t, func() bool { return s.Snapshot().Rooms == 0 })
}

func TestCloudFragmentOrderingAndGeneration(t *testing.T) {
	s, endpoint := listenTest(t, ServerConfig{})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	host, room := createTest(t, ctx, endpoint, s.cfg.Admin)
	guest, state := joinTest(t, ctx, endpoint, room)
	send := func(frames ...[]byte) {
		t.Helper()
		guest.mu.Lock()
		defer guest.mu.Unlock()
		for _, frame := range frames {
			if err := guest.sendLocked(Data, 0, room.PeerID, frame); err != nil {
				t.Fatal(err)
			}
		}
	}
	data := bytes.Repeat([]byte{9}, 1200)
	frames, _ := icv6frame.FragmentInner(icv6frame.InnerKindData, 0, state.Generation, 1, data, FragmentPayload)
	send(frames[1], frames[1], frames[0], frames[0], frames[1])
	if msg, err := host.RecvICV6(ctx); err != nil || !bytes.Equal(data, msg.Payload) {
		t.Fatalf("fragment shuffle: %v", err)
	}
	gap, _ := icv6frame.FragmentInner(icv6frame.InnerKindData, 0, state.Generation, 2, data, FragmentPayload)
	send(gap[0])
	next, err := guest.Resume(ctx)
	if err != nil {
		t.Fatal(err)
	}
	newFrames, _ := icv6frame.FragmentInner(icv6frame.InnerKindData, 0, next.Generation, 2, data, FragmentPayload)
	send(gap[1], newFrames[1], newFrames[0])
	if msg, err := host.RecvICV6(ctx); err != nil || !bytes.Equal(data, msg.Payload) {
		t.Fatalf("new generation assembly: %v", err)
	}
	brief, stop := context.WithTimeout(ctx, 80*time.Millisecond)
	defer stop()
	if _, err := host.RecvICV6(brief); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("duplicate or mixed-generation message delivered: %v", err)
	}
}
