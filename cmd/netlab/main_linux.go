// Run the exact player options against a private Linux test adapter. Read credentials on stdin.
package main

import (
	"civlink/core/wan"
	"encoding/base64"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"
	"time"
)

// execCore can be swapped in tests; -profile-only never reaches it.
var execCore = func(path string, flags []string, env string) error {
	return syscall.Exec(path, append([]string{path}, flags...), []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "HOME=/tmp", env})
}

func main() {
	p2p := flag.Bool("p2p", false, "experimental EasyTier P2P switch (default off; baseline is pure QUIC relay)")
	ipv6 := flag.Bool("ipv6", false, "experimental IPv6 flag (requires -p2p; default off)")
	sym := flag.Bool("sym", false, "experimental symmetric-NAT punch (requires -p2p; off by default)")
	stun := flag.String("stun", "", "comma-separated STUN servers for the experimental P2P mode (empty keeps STUN disabled)")
	profileOnly := flag.Bool("profile-only", false, "print the effective engine flags for the chosen profile and exit (no engine exec)")
	flag.Parse()
	args := flag.Args()
	if len(args) != 3 {
		panic("netlab [-p2p] [-ipv6] [-sym] [-stun a:3478,b:3478] [-profile-only] CORE SERVER_IP SEAT")
	}
	seat, e := strconvAtoi(args[2])
	if e != nil {
		panic("seat")
	}
	data, e := io.ReadAll(io.LimitReader(os.Stdin, 2048))
	if e != nil {
		panic("read")
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		data = []byte(syntheticRoom())
	}
	r, e := wan.FromHub(args[1], data, time.Now())
	if e != nil {
		panic(e)
	}
	p := wan.P2PProfile{EnableP2P: *p2p, EnableSymPunch: *sym && *p2p, EnableIPv6: *ipv6 && *p2p, StunServers: splitList(*stun)}
	flags, e := r.ArgsWithProfile(seat, p)
	if e != nil {
		panic(e)
	}
	fmt.Fprintln(os.Stderr, "validated invitation; profile:", profileDesc(p))
	if *profileOnly {
		fmt.Println(strings.Join(flags, " "))
		return
	}
	panic(execCore(args[0], flags, r.CredentialEnv()))
}

func strconvAtoi(s string) (int, error) {
	n := 0
	if s == "" {
		return 0, fmt.Errorf("empty seat")
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0, fmt.Errorf("bad seat %q", s)
		}
		n = n*10 + int(c-'0')
	}
	return n, nil
}

func splitList(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	var out []string
	for _, part := range strings.Split(s, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

func profileDesc(p wan.P2PProfile) string {
	return fmt.Sprintf("p2p=%v sym=%v ipv6=%v stun=%d", p.EnableP2P, p.EnableSymPunch, p.EnableIPv6, len(p.StunServers))
}

// syntheticRoom builds the same fixed hub response used in tests: a 32-byte
// secret (base64) and a one-hour expiry. Only -profile-only and tests use it.
func syntheticRoom() string {
	key := make([]byte, 32)
	key[0] = 8
	secret := base64.StdEncoding.EncodeToString(key)
	return fmt.Sprintf(`{"credential_secret":"%s","expiry_unix":%d}`, secret, time.Now().Add(time.Hour).Unix())
}
