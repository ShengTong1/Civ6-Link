// Package bridge implements the M2 scheme-1 out-of-process Bridge for track B
// (injciv6 / hookdll64.dll). It leaves hookdll64.dll speaking plaintext ICV6 on
// isolated loopback ports while transporting ICV6 datagrams between Bridges over
// STUN-assisted UDP hole punching with a CVLR-compatible cloud relay (UDP 34800)
// as signaling and fallback path.
//
// Bridge is strictly opt-in: nothing in this package changes existing track B
// direct mode or track A unless a caller explicitly starts a Bridge and applies
// the Bridge DLLConfig presets returned here.
package bridge

import (
	"errors"
	"fmt"
	"net"
	"strings"
	"time"
)

const (
	RoleHost   = "host"
	RoleClient = "client"
)

// Port layout and reserved ports (see docs/BRIDGE_M2.md).
const (
	DefaultClientDataPort     uint16 = 46300
	DefaultClientDiscPortBase uint16 = 46301
	ClientDiscPortCount              = 4 // 46301..46304

	DefaultGamePort     uint16 = 62056
	LegacyConflictPort  uint16 = 62057 // CivLink-work 62057 conflict: never bind
	DefaultDiscPortBase uint16 = 62900
	DiscoveryPortLast   uint16 = 62999 // 62900..62999 never bound by Bridge

	CloudRelayPort uint16 = 34800 // track B relay / hole-punch coordination
	CloudCL2Port   uint16 = 34837 // track A CL2 EasyTier hub (untouched)

	// CloudRelayPresetAddr is only a preset string constant. New/Start never dial
	// it implicitly; tests and bridgelab always pass an explicit loopback relay.
	CloudRelayPresetAddr = "43.155.178.217:34800"
	CloudRelayDefaultIP  = "43.155.178.217"

	CL2HubIP  = "10.216.73.1"
	CL2Subnet = "10.216.73.0/24"

	// ICV6 wire limits from native/injciv6/src/overlay_engine.cpp and overlay_proto.h.
	ICV6MaxPayload   = 4096
	ICV6DirectHdrLen = 16
	ICV6RelayHdrLen  = 20
	MaxICV6Datagram  = ICV6MaxPayload + ICV6RelayHdrLen // 4116 bytes

	// DefaultHostPeerID is the conventional CVLR/Bridge peer ID of the host Bridge.
	DefaultHostPeerID uint32 = 1
)

// IsReservedLocalPort reports ports owned by hookdll64.dll or legacy CivLink-work
// that a guest Bridge loopback socket must never occupy.
func IsReservedLocalPort(p uint16) bool {
	if p == DefaultGamePort || p == LegacyConflictPort {
		return true
	}
	return p >= DefaultDiscPortBase && p <= DiscoveryPortLast
}

// ValidateGuestBridgePorts checks that the guest Bridge data port and the 4
// discovery ports are isolated from each other and from 62056/62057/62900-62999.
func ValidateGuestBridgePorts(dataPort, discBase uint16) error {
	if dataPort == 0 || discBase == 0 {
		return errors.New("bridge loopback ports must be non-zero")
	}
	if int(discBase)+ClientDiscPortCount-1 > 65535 {
		return errors.New("discovery port range exceeds 65535")
	}
	if IsReservedLocalPort(dataPort) {
		return fmt.Errorf("bridge data port %d conflicts with reserved 62056/62057/62900-62999", dataPort)
	}
	for i := 0; i < ClientDiscPortCount; i++ {
		p := uint16(int(discBase) + i)
		if IsReservedLocalPort(p) {
			return fmt.Errorf("bridge discovery port %d conflicts with reserved 62056/62057/62900-62999", p)
		}
		if p == dataPort {
			return fmt.Errorf("bridge discovery port %d overlaps data port %d", p, dataPort)
		}
	}
	return nil
}

// ProbeGuestPorts finds an available guest data port and 4 consecutive discovery
// ports on 127.0.0.1, starting with the preferred ports (or defaults when 0).
// Port availability is only a snapshot; callers should bind immediately.
func ProbeGuestPorts(preferredData, preferredDiscBase uint16) (uint16, uint16, error) {
	d0 := preferredData
	if d0 == 0 {
		d0 = DefaultClientDataPort
	}
	b0 := preferredDiscBase
	if b0 == 0 {
		b0 = DefaultClientDiscPortBase
	}
	free := func(port uint16) bool {
		c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: int(port)})
		if err != nil {
			return false
		}
		c.Close()
		return true
	}
	for delta := 0; delta < 512; delta++ {
		dp := int(d0) + delta
		bp := int(b0) + delta*ClientDiscPortCount
		if dp > 65535 || bp > 65535-3 {
			break
		}
		if ValidateGuestBridgePorts(uint16(dp), uint16(bp)) != nil {
			continue
		}
		ok := free(uint16(dp))
		for i := 0; ok && i < ClientDiscPortCount; i++ {
			ok = free(uint16(bp + i))
		}
		if ok {
			return uint16(dp), uint16(bp), nil
		}
	}
	return 0, 0, errors.New("no free isolated loopback port range found for Bridge")
}

// BridgeConfig configures one out-of-process Bridge instance.
type BridgeConfig struct {
	Role       string // RoleHost or RoleClient
	Room       uint32 // CVLR room ID (must be non-zero)
	PeerID     uint32 // CVLR/Bridge peer ID; 0 = DefaultHostPeerID for host, random for client
	HostPeerID uint32 // client only: host Bridge PeerID (0 = DefaultHostPeerID)

	RelayAddr       string // host:port of CVLR relay (UDP 34800 on cloud; loopback in tests)
	RelayToken      uint64 // 8-byte REGISTER token (also authenticates punch probes)
	RequireRelay    bool   // fail Start if initial relay REGISTER is not acknowledged
	RegisterTimeout time.Duration

	// HolePunch enables Bridge-level P2P hole punching between Bridges.
	// It is independent from ICV6's enable_p2p, which Bridge presets always force
	// to false inside hookdll64.dll so the two layers never fight.
	HolePunch         bool
	STUNServers       []string // optional RFC 5389 STUN server host:port list
	DirectIdleTimeout time.Duration

	WANBind string // WAN UDP socket bind address (default "0.0.0.0:0"; use "127.0.0.1:0" for loopback tests)

	// Guest-side loopback listeners facing local hookdll64.dll.
	DataBind     string // default "127.0.0.1"
	DataPort     uint16 // default 46300
	DiscPortBase uint16 // default 46301 (binds DiscPortBase..DiscPortBase+3)

	// Host-side targets where hookdll64.dll sockets listen on the host machine.
	HostGameTarget  string   // default "127.0.0.1:62056"
	HostDiscTargets []string // default 127.0.0.1:62900..62903

	FragPayloadSize     int           // inner fragment payload (default 1200; max 1352)
	ReassemblyTimeout   time.Duration // default 3s
	PerGuestIdleTimeout time.Duration // host per-guest socket idle close (default 45s)
}

// DefaultBridgeConfig returns safe defaults for role (never enables cloud dialing
// by itself: RelayAddr stays empty and must be supplied explicitly).
func DefaultBridgeConfig(role string) BridgeConfig {
	c := BridgeConfig{
		Role:                role,
		HolePunch:           true,
		WANBind:             "0.0.0.0:0",
		DataBind:            "127.0.0.1",
		DataPort:            DefaultClientDataPort,
		DiscPortBase:        DefaultClientDiscPortBase,
		HostGameTarget:      "127.0.0.1:62056",
		FragPayloadSize:     DefaultFragPayload,
		ReassemblyTimeout:   3 * time.Second,
		RegisterTimeout:     2 * time.Second,
		DirectIdleTimeout:   12 * time.Second,
		PerGuestIdleTimeout: 45 * time.Second,
	}
	c.HostDiscTargets = make([]string, ClientDiscPortCount)
	for i := range c.HostDiscTargets {
		c.HostDiscTargets[i] = fmt.Sprintf("127.0.0.1:%d", int(DefaultDiscPortBase)+i)
	}
	if role == RoleClient {
		c.HostPeerID = DefaultHostPeerID
	}
	return c
}

func (c *BridgeConfig) normalize() error {
	if c.Role != RoleHost && c.Role != RoleClient {
		return fmt.Errorf("invalid bridge role %q", c.Role)
	}
	if c.Room == 0 {
		return errors.New("bridge room ID must be non-zero")
	}
	if c.PeerID == 0 {
		if c.Role == RoleHost {
			c.PeerID = DefaultHostPeerID
		} else {
			c.PeerID = randomPeerID(c.Room)
		}
	}
	if c.Role == RoleClient {
		if c.HostPeerID == 0 {
			c.HostPeerID = DefaultHostPeerID
		}
		if c.PeerID == c.HostPeerID {
			return errors.New("bridge PeerID must differ from HostPeerID")
		}
	}
	if strings.TrimSpace(c.RelayAddr) == "" {
		return errors.New("bridge RelayAddr is required (explicit loopback or cloud relay address)")
	}
	if c.RegisterTimeout <= 0 {
		c.RegisterTimeout = 2 * time.Second
	}
	if c.DirectIdleTimeout <= 0 {
		c.DirectIdleTimeout = 12 * time.Second
	}
	if c.ReassemblyTimeout <= 0 {
		c.ReassemblyTimeout = 3 * time.Second
	}
	if c.PerGuestIdleTimeout <= 0 {
		c.PerGuestIdleTimeout = 45 * time.Second
	}
	if c.FragPayloadSize == 0 {
		c.FragPayloadSize = DefaultFragPayload
	}
	if c.FragPayloadSize < 128 || c.FragPayloadSize > CVLRMaxPayload-InnerHdrLen {
		return fmt.Errorf("FragPayloadSize %d out of range [128, %d]", c.FragPayloadSize, CVLRMaxPayload-InnerHdrLen)
	}
	if c.WANBind == "" {
		c.WANBind = "0.0.0.0:0"
	}
	if c.DataBind == "" {
		c.DataBind = "127.0.0.1"
	}
	if ip := net.ParseIP(c.DataBind); ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("DataBind %q must be a loopback IP (Bridge only faces local hookdll64.dll)", c.DataBind)
	}
	if c.DataPort == 0 {
		c.DataPort = DefaultClientDataPort
	}
	if c.DiscPortBase == 0 {
		c.DiscPortBase = DefaultClientDiscPortBase
	}
	if c.Role == RoleClient {
		if err := ValidateGuestBridgePorts(c.DataPort, c.DiscPortBase); err != nil {
			return err
		}
	}
	if c.HostGameTarget == "" {
		c.HostGameTarget = "127.0.0.1:62056"
	}
	if len(c.HostDiscTargets) == 0 {
		c.HostDiscTargets = make([]string, ClientDiscPortCount)
		for i := range c.HostDiscTargets {
			c.HostDiscTargets[i] = fmt.Sprintf("127.0.0.1:%d", int(DefaultDiscPortBase)+i)
		}
	}
	if len(c.HostDiscTargets) < ClientDiscPortCount {
		return fmt.Errorf("HostDiscTargets needs at least %d entries", ClientDiscPortCount)
	}
	return nil
}

// DLLConfig mirrors injciv6-config.json (icv6_config.cpp). Defined locally so
// core/bridge does not modify or depend on M0/M1 files in core/inject.
type DLLConfig struct {
	Version             int    `json:"version"`
	Role                string `json:"role"`
	Mode                string `json:"mode"`
	HostAddress         string `json:"host_address"`
	HostPort            uint16 `json:"host_port"`
	GamePort            uint16 `json:"game_port"`
	DiscoveryPortBase   uint16 `json:"discovery_port_base"`
	BridgeDiscoveryBase uint16 `json:"bridge_discovery_base,omitempty"`
	EnableP2P           bool   `json:"enable_p2p"`
	EnableEnginePatch   bool   `json:"enable_engine_patch"`
	VlanBroadcastFanout bool   `json:"vlan_broadcast_fanout"`
	MtuClamp1200        bool   `json:"mtu_clamp_1200"`
	LogLevel            int    `json:"log_level"`
	ConfigSeq           uint32 `json:"config_seq"`
	DebugDropDirect     bool   `json:"debug_drop_direct,omitempty"`
	DebugBlockP2P       bool   `json:"debug_block_p2p,omitempty"`
}

func (c DLLConfig) Validate() error {
	switch c.Role {
	case RoleHost, RoleClient:
	default:
		return errors.New("role must be host or client")
	}
	switch c.Mode {
	case "auto", "ipv4", "ipv6", "vlan_broadcast":
	default:
		return fmt.Errorf("invalid mode %q", c.Mode)
	}
	if c.HostPort == 0 || c.GamePort == 0 || c.DiscoveryPortBase == 0 || c.DiscoveryPortBase > 65535-99 {
		return errors.New("port fields must be 1..65535 and discovery_port_base <= 65436")
	}
	if c.BridgeDiscoveryBase != 0 {
		if c.Role != RoleClient {
			return errors.New("bridge_discovery_base is only used by the client")
		}
		if err := ValidateGuestBridgePorts(c.HostPort, c.BridgeDiscoveryBase); err != nil {
			return err
		}
	}
	if c.LogLevel < 0 || c.LogLevel > 3 {
		return errors.New("log_level must be 0..3")
	}
	if len(c.HostAddress) > 255 || strings.ContainsAny(c.HostAddress, " \t\r\n") {
		return errors.New("invalid host_address")
	}
	return nil
}

// GuestBridgeDLLConfig builds the injciv6 config for a guest joining through a
// local Bridge listening on the default discovery ports.
func GuestBridgeDLLConfig(dataPort uint16) DLLConfig {
	return GuestBridgeDLLConfigForPorts(dataPort, DefaultClientDiscPortBase)
}

// GuestBridgeDLLConfigForPorts uses the same data and discovery ports as the
// local Guest Bridge. Zero selects the default for either port.
func GuestBridgeDLLConfigForPorts(dataPort, discBase uint16) DLLConfig {
	if dataPort == 0 {
		dataPort = DefaultClientDataPort
	}
	if discBase == 0 {
		discBase = DefaultClientDiscPortBase
	}
	return DLLConfig{
		Version:             2,
		Role:                RoleClient,
		Mode:                "ipv4",
		HostAddress:         "127.0.0.1",
		HostPort:            dataPort,
		GamePort:            DefaultGamePort,
		DiscoveryPortBase:   DefaultDiscPortBase,
		BridgeDiscoveryBase: discBase,
		EnableP2P:           false,
		EnableEnginePatch:   true,
		VlanBroadcastFanout: true,
		MtuClamp1200:        false, // reserved in icv6_config.h; Bridge handles MTU losslessly
		LogLevel:            2,
	}
}

// HostBridgeDLLConfig builds the injciv6 config for a host whose game DLL is fed
// by a local Host Bridge over per-guest loopback source ports.
func HostBridgeDLLConfig() DLLConfig {
	return DLLConfig{
		Version:             2,
		Role:                RoleHost,
		Mode:                "auto",
		HostAddress:         "",
		HostPort:            DefaultGamePort,
		GamePort:            DefaultGamePort,
		DiscoveryPortBase:   DefaultDiscPortBase,
		EnableP2P:           false,
		EnableEnginePatch:   true,
		VlanBroadcastFanout: true,
		MtuClamp1200:        false,
		LogLevel:            2,
	}
}

// VLANBroadcastOverlayDLLConfig is the optional scheme-2 preset for joining a
// room on the CL2 virtual LAN: mode=vlan_broadcast + enable_p2p=false so only
// CL2 carries P2P/relay and injciv6 only supplements discovery broadcasts.
// hostIP may be empty (pure broadcast) or CL2HubIP ("10.216.73.1").
func VLANBroadcastOverlayDLLConfig(hostIP string) DLLConfig {
	return DLLConfig{
		Version:             2,
		Role:                RoleClient,
		Mode:                "vlan_broadcast",
		HostAddress:         hostIP,
		HostPort:            DefaultGamePort,
		GamePort:            DefaultGamePort,
		DiscoveryPortBase:   DefaultDiscPortBase,
		EnableP2P:           false,
		EnableEnginePatch:   true,
		VlanBroadcastFanout: true,
		MtuClamp1200:        false,
		LogLevel:            2,
	}
}
