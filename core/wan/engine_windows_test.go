package wan

import (
	"context"
	"golang.org/x/sys/windows"
	"net"
	"os"
	"slices"
	"testing"
	"time"
)

func TestRPCSelection(t *testing.T) {
	address, e := net.Listen("tcp4", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	defer address.Close()
	chosen, e := freeRPC()
	if e != nil || chosen == address.Addr().String() {
		t.Fatal("RPC collision")
	}
	host, _, e := net.SplitHostPort(chosen)
	if e != nil || host != "127.0.0.1" {
		t.Fatal("RPC must stay local")
	}
}
func TestWindowsHub(t *testing.T) {
	if os.Getenv("CIVLINK_TEST_HUB") != "1" || testing.Short() {
		t.Skip("optional operator-run cloud test")
	}
	if e := CheckEngine(); e != nil {
		t.Fatal(e)
	}
	parent, cancel := context.WithTimeout(context.Background(), 37*time.Second)
	defer cancel()
	r, e := Manage(parent, false)
	if e != nil {
		t.Fatal(e)
	}
	rpc, e := freeRPC()
	if e != nil {
		t.Fatal(e)
	}
	dir, e := cacheDir()
	if e != nil {
		t.Fatal(e)
	}
	args, e := windowsArgs(r, 3, rpc)
	if e != nil {
		t.Fatal(e)
	}
	if !slices.Contains(args, "quic://"+r.Hub.String()+":34837") {
		t.Fatal("wrong transport")
	}
	c := command(parent, dir, core, append(args, "--no-tun", "true")...)
	c.Env = append(c.Env, r.CredentialEnv())
	if e = c.Start(); e != nil {
		t.Fatal(e)
	}
	defer func() { cancel(); _ = c.Wait() }()
	j, e := jobFor(c.Process)
	if e != nil {
		t.Fatal(e)
	}
	defer windows.CloseHandle(j)
	for i := 0; i < 15; i++ {
		time.Sleep(time.Second)
		b, e := command(parent, dir, cli, "-p", rpc, "-o", "json", "peer").Output()
		if e != nil {
			continue
		}
		p, e := Status(b, 3)
		if e == nil && p.Online {
			t.Log("Windows QUIC handshake, slots", p.Members, "ms", p.Latency)
			return
		}
	}
	t.Fatal("Windows peer missing")
}
