// Command cloudlab is the CVLR v2 (cloud relay) test tool for CivLink.
//
// It has two operating modes sharing one binary:
//
//	-mode local  (default) In-process loopback simulation. Starts a local
//	  CVLR v2 relay on 127.0.0.1:0 with a throwaway test administrator
//	  credential, then drives one host plus -guests simulated guests (each
//	  with its own Client/UDP socket). It exercises room creation, invitation
//	  join, negative credential/invite cases, the ICV6 data plane across
//	  channels and boundary sizes, host relay semantics, multi-room isolation
//	  and a RESUME reconnect. It prints an assertion summary and
//	  "CLOUDLAB ALL PASS" / "CLOUDLAB FAIL" and exits non-zero on failure.
//
//	-mode host / -mode guest  Cross-network acceptance harness for the later
//	  M5 task. The host creates a room on an explicit -relay and prints the
//	  CLB3 invitation; guests join with -invite. Both sides exchange numbered
//	  request/response samples and print a SUMMARY line with per-direction
//	  counts, loss, RTT P50/P95/max and byte/packet totals. No cloud host is
//	  ever contacted unless -relay is given explicitly, and no production
//	  administrator credential is ever hard-coded.
//
// Loopback-only by default: the local mode never binds public interfaces and
// never contacts cloud hosts. The host/guest modes require an explicit -relay.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"time"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr *os.File) int {
	fs := flag.NewFlagSet("cloudlab", flag.ContinueOnError)
	fs.SetOutput(stderr)

	mode := fs.String("mode", "local", "local | host | guest")
	guests := fs.Int("guests", 3, "local mode: number of simulated guests (1..15; host + guests <= 16)")
	rounds := fs.Int("rounds", 1, "local mode: data-plane waves per scenario")
	verbose := fs.Bool("verbose", false, "local mode: print every assertion line")
	timeout := fs.Duration("timeout", 60*time.Second, "overall wall-clock budget for the run")

	// host / guest shared flags.
	relay := fs.String("relay", "", "host/guest: relay host:port (required; never defaults to a cloud host)")
	adminFile := fs.String("admin-credential-file", "", "host: path to a file holding the 32-byte hex admin credential (contents never printed)")
	invite := fs.String("invite", "", "guest: CLB3 invitation string")
	inviteOut := fs.String("invite-out", "", "host: write the CLB3 invitation to this file as well as stdout")
	duration := fs.Duration("duration", 20*time.Second, "host/guest: run duration")
	samples := fs.Int("samples", 200, "host/guest: number of request/response samples per direction")
	interval := fs.Duration("interval", 20*time.Millisecond, "host/guest: pause between samples")
	payloadSize := fs.Int("payload-size", 1136, "host/guest: ICV6 payload bytes per sample (1..4116)")
	channel := fs.Int("channel", 0, "host/guest: data channel (0..4)")
	jsonOut := fs.Bool("json", false, "host/guest: print the summary as JSON")
	allowLoopback := fs.Bool("allow-loopback", false, "host/guest: allow a loopback/private -relay for local self-test (CLB3 carries a placeholder endpoint; guest uses -relay)")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(stderr, "cloudlab: unexpected positional arguments")
		return 2
	}

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()

	switch *mode {
	case "local":
		return runLocal(ctx, localOptions{
			Guests: *guests, Rounds: *rounds, Verbose: *verbose,
			Stdout: stdout, Stderr: stderr,
		})
	case "host":
		return runHost(ctx, hostOptions{
			Relay: *relay, AdminFile: *adminFile, InviteOut: *inviteOut,
			Duration: *duration, Samples: *samples, Interval: *interval,
			PayloadSize: *payloadSize, Channel: *channel, JSON: *jsonOut,
			AllowLoopback: *allowLoopback,
			Stdout:        stdout, Stderr: stderr,
		})
	case "guest":
		return runGuest(ctx, guestOptions{
			Relay: *relay, Invite: *invite,
			Duration: *duration, Samples: *samples, Interval: *interval,
			PayloadSize: *payloadSize, Channel: *channel, JSON: *jsonOut,
			AllowLoopback: *allowLoopback,
			Stdout:        stdout, Stderr: stderr,
		})
	default:
		fmt.Fprintf(stderr, "cloudlab: invalid -mode %q (want local, host or guest)\n", *mode)
		return 2
	}
}
