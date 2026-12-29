package main

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"civlink/core/netx"
)

func TestSendWithoutVerifiedReplies(t *testing.T) {
	loopback := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)}
	silent, err := net.ListenUDP("udp4", loopback)
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	client, err := netx.ListenPinnedUDP(context.Background(), "udp4", loopback, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if err := send(client, silent.LocalAddr().(*net.UDPAddr), 1, 30*time.Millisecond, 0, ""); err == nil ||
		!strings.Contains(err.Error(), "no verified replies") {
		t.Fatalf("send returned %v", err)
	}
}
