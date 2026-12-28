// bridgelab runs the M2 out-of-process Bridge local multi-node simulator:
// 1 simulated host (hookdll64.dll wire model) + 1 Host Bridge + N simulated
// guests each with their own Guest Bridge, plus a loopback-only CVLR relay
// (port 34800-compatible wire format) and a local RFC 5389 STUN server.
//
// Loopback-only: it never binds public interfaces, never contacts cloud hosts,
// never injects game processes and requires no administrator privileges.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"os"

	"civlink/core/bridge"
	"civlink/core/bridge/simlab"
)

func main() {
	guests := flag.Int("guests", 3, "number of simulated guests (2..8)")
	rounds := flag.Int("rounds", 3, "unicast matrix waves per scenario")
	mode := flag.String("mode", "both", "p2p | relay | both")
	dataPort := flag.Uint("data-port", 46300, "guest Bridge loopback data port (never 62056/62057/62900-62999)")
	discPort := flag.Uint("disc-port", 46301, "guest Bridge loopback discovery base port (binds 4 consecutive ports)")
	relayPort := flag.Uint("local-relay-port", 0, "local loopback relay UDP port (default 0 = ephemeral; 34800 allowed on 127.0.0.1)")
	printConfig := flag.Bool("print-config", false, "print Bridge DLL config presets and exit")
	verbose := flag.Bool("v", true, "print per-check assertion lines")
	flag.Parse()

	if *dataPort > 65535 || *discPort > 65535 || *relayPort > 65535 {
		fatalf("port flag out of range")
	}
	if err := bridge.ValidateGuestBridgePorts(uint16(*dataPort), uint16(*discPort)); err != nil {
		fatalf("invalid Bridge loopback ports: %v", err)
	}
	if *printConfig {
		out := map[string]bridge.DLLConfig{
			"guest_bridge":     bridge.GuestBridgeDLLConfigForPorts(uint16(*dataPort), uint16(*discPort)),
			"host_bridge":      bridge.HostBridgeDLLConfig(),
			"cl2_vlan_overlay": bridge.VLANBroadcastOverlayDLLConfig(bridge.CL2HubIP),
		}
		b, _ := json.MarshalIndent(out, "", "  ")
		fmt.Println(string(b))
		return
	}
	relayBind := fmt.Sprintf("127.0.0.1:%d", *relayPort)
	// Refuse non-loopback relay binds (relayPort is numeric port only, host fixed 127.0.0.1).
	if ip := net.ParseIP("127.0.0.1"); !ip.IsLoopback() {
		fatalf("loopback invariant broken")
	}

	fmt.Println("CivLink M2 B线进程外 Bridge 本机仿真 (loopback only, CVLR + STUN + hole punch, fallback relay)")
	fmt.Printf("端口规划: 客机 Bridge 数据 127.0.0.x:%d, 发现 %d..%d (与 62056/62057/62900-62999 完全隔离); 本地模拟中继 %s\n",
		*dataPort, *discPort, *discPort+bridge.ClientDiscPortCount-1, relayBind)

	runOne := func(label string, punch bool) bool {
		r, err := simlab.Run(simlab.Options{
			Guests:         *guests,
			Rounds:         *rounds,
			HolePunch:      punch,
			DataPort:       uint16(*dataPort),
			DiscPortBase:   uint16(*discPort),
			LocalRelayBind: relayBind,
		})
		fmt.Printf("\n=== Scenario: %s (HolePunch=%v) ===\n", label, punch)
		if *verbose {
			for _, line := range r.Checks {
				fmt.Println("  " + line)
			}
		}
		fmt.Printf("SUMMARY %s\n", r.Summary())
		if err != nil {
			fmt.Printf("RESULT %s: FAIL (%v)\n", label, err)
			return false
		}
		fmt.Printf("RESULT %s: PASS (asserts=%d fails=%d)\n", label, r.Asserts, r.Fails)
		return true
	}

	ok := true
	switch *mode {
	case "p2p":
		ok = runOne("P2P + CVLR relay fallback + relay cutover", true)
	case "relay":
		ok = runOne("CVLR relay fallback only (HolePunch=false)", false)
	case "both":
		ok = runOne("P2P + CVLR relay fallback + relay cutover", true)
		ok = runOne("CVLR relay fallback only (HolePunch=false)", false) && ok
	default:
		fatalf("invalid -mode %q (want p2p, relay or both)", *mode)
	}
	if !ok {
		fmt.Println("BRIDGELAB FAILED")
		os.Exit(1)
	}
	fmt.Println("BRIDGELAB ALL PASS")
}

func fatalf(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "bridgelab: "+format+"\n", a...)
	os.Exit(2)
}
