// Command civlink-relay runs the CivLink B-line relay and STUN listeners.
package main

import (
	"civlink/core/bridge"
	cloudrelay "civlink/core/relay"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"
)

var version = "dev" // Set by the release build.

type settings struct {
	relayBind   string
	stunBind    string
	token       uint64
	showVersion bool
	cloudMode   string
	cloud       cloudrelay.ServerConfig
}

func parseArgs(args []string, envToken string, output io.Writer) (settings, error) {
	var cfg settings
	flags := flag.NewFlagSet("civlink-relay", flag.ContinueOnError)
	flags.SetOutput(output)
	flags.StringVar(&cfg.relayBind, "relay-bind", fmt.Sprintf("0.0.0.0:%d", bridge.CloudRelayPort), "CVLR UDP IP:port, or off")
	flags.StringVar(&cfg.stunBind, "stun-bind", "0.0.0.0:3478", "STUN UDP IP:port, or off")
	token := flags.String("token", "", "nonzero decimal uint64; defaults to CIVLINK_RELAY_TOKEN")
	flags.StringVar(&cfg.cloudMode, "cloud", "auto", "CVLR v2 plaintext mode: auto, on, or off")
	flags.IntVar(&cfg.cloud.MaxRooms, "cloud-rooms", 64, "maximum concurrent cloud rooms")
	flags.IntVar(&cfg.cloud.MaxMembers, "cloud-members", 512, "maximum cloud members including reconnect reservations")
	flags.IntVar(&cfg.cloud.RoomCapacity, "cloud-room-capacity", 16, "maximum cloud members per room")
	flags.IntVar(&cfg.cloud.PeerPPS, "cloud-peer-pps", 250, "cloud packets per second per peer per direction")
	flags.IntVar(&cfg.cloud.PeerBPS, "cloud-peer-bps", 256<<10, "cloud bytes per second per peer per direction")
	flags.IntVar(&cfg.cloud.RoomPPS, "cloud-room-pps", 4000, "cloud room outgoing packets per second")
	flags.IntVar(&cfg.cloud.RoomBPS, "cloud-room-bps", 4<<20, "cloud room outgoing bytes per second")
	flags.DurationVar(&cfg.cloud.RoomTTL, "cloud-room-ttl", 24*time.Hour, "maximum cloud room lifetime")
	flags.DurationVar(&cfg.cloud.InviteTTL, "cloud-invite-ttl", 4*time.Hour, "cloud invitation lifetime")
	flags.DurationVar(&cfg.cloud.IdleTimeout, "cloud-idle", 45*time.Second, "cloud association idle timeout")
	flags.DurationVar(&cfg.cloud.ResumeGrace, "cloud-resume-grace", time.Minute, "cloud member retention after association timeout")
	flags.BoolVar(&cfg.showVersion, "version", false, "print the version and exit")
	if err := flags.Parse(args); err != nil {
		return cfg, err
	}
	if flags.NArg() != 0 {
		return cfg, errors.New("unexpected positional arguments")
	}
	if cfg.showVersion {
		return cfg, nil
	}
	for _, bind := range []struct{ name, value string }{
		{"relay-bind", cfg.relayBind}, {"stun-bind", cfg.stunBind},
	} {
		if bind.value == "off" {
			continue
		}
		if _, err := netip.ParseAddrPort(bind.value); err != nil {
			return cfg, fmt.Errorf("--%s requires an IP and numeric port in 0..65535, or off", bind.name)
		}
	}
	if cfg.relayBind == "off" && cfg.stunBind == "off" {
		return cfg, errors.New("enable at least one listener")
	}
	tokenExplicit := false
	flags.Visit(func(f *flag.Flag) {
		if f.Name == "token" {
			tokenExplicit = true
		}
	})
	value := envToken
	if tokenExplicit {
		value = *token
	}
	if cfg.relayBind != "off" || tokenExplicit {
		n, err := strconv.ParseUint(value, 10, 64)
		if err != nil || n == 0 {
			return cfg, errors.New("set --token or CIVLINK_RELAY_TOKEN to a nonzero decimal uint64")
		}
		cfg.token = n
	}
	switch cfg.cloudMode {
	case "auto", "on", "off":
	default:
		return cfg, errors.New("--cloud requires auto, on, or off")
	}
	if cfg.relayBind == "off" && cfg.cloudMode == "on" {
		return cfg, errors.New("--cloud=on requires the relay UDP listener")
	}
	return cfg, nil
}

// applyCloudEnv keeps legacy deployments enabled without a cloud credential.
func (cfg *settings) applyCloudEnv(value string) error {
	if cfg.relayBind == "off" || cfg.cloudMode == "off" || cfg.cloudMode == "auto" && value == "" {
		return nil
	}
	key, err := cloudrelay.ParseCredential(value)
	if err != nil {
		return errors.New("set CIVLINK_CLOUD_ADMIN to a nonzero 32-byte hex credential")
	}
	cfg.cloud.Admin = key
	return nil
}

func serve(ctx context.Context, cfg settings, logger *slog.Logger) error {
	var relay *bridge.RelayServer
	var stun *bridge.STUNServer
	var cloud *cloudrelay.Server
	var relayDone, stunDone <-chan struct{}
	if cfg.relayBind != "off" {
		var err error
		var protocol bridge.UDPProtocol
		if cfg.cloudMode == "on" && cfg.cloud.Admin == (cloudrelay.Credential{}) {
			return errors.New("CVLR v2 requires CIVLINK_CLOUD_ADMIN")
		}
		if cfg.cloud.Admin != (cloudrelay.Credential{}) && cfg.cloudMode != "off" {
			cloud, err = cloudrelay.NewServer(cfg.cloud)
			if err != nil {
				return err
			}
			protocol = cloud
		}
		relay, err = bridge.StartRelayWithProtocol(cfg.relayBind, cfg.token, protocol)
		if err != nil {
			return fmt.Errorf("listen CVLR: %w", err)
		}
		defer relay.Close()
		relayDone = relay.Done()
	}
	if cfg.stunBind != "off" {
		var err error
		stun, err = bridge.StartSTUN(cfg.stunBind)
		if err != nil {
			return fmt.Errorf("listen STUN: %w", err)
		}
		defer stun.Close()
		stunDone = stun.Done()
	}

	relayAddr, stunAddr := "off", "off"
	if relay != nil {
		relayAddr = relay.LocalAddr().String()
	}
	if stun != nil {
		stunAddr = stun.Addr().String()
	}
	cloudMode := "off"
	if cloud != nil {
		cloudMode = "plaintext, unencrypted / ??????"
	}
	logger.Info("listening", "version", version, "relay_udp", relayAddr, "stun_udp", stunAddr, "cloud_v2", cloudMode)

	logStats := func(message string) {
		var forwarded, dropped, registered, replies uint64
		if relay != nil {
			forwarded, dropped, registered = relay.Stats()
		}
		if stun != nil {
			replies = stun.Replies()
		}
		fields := []any{"relay_forwarded", forwarded, "relay_dropped", dropped, "relay_registrations", registered, "stun_replies", replies}
		if cloud != nil {
			fields = append(fields, "cloud_v2", cloud.Snapshot())
		}
		logger.Info(message, fields...)
	}
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			if relay != nil {
				relay.Close()
			}
			if stun != nil {
				stun.Close()
			}
			logStats("stopped")
			return nil
		case <-relayDone:
			return fmt.Errorf("CVLR listener stopped: %w", relay.Err())
		case <-stunDone:
			return fmt.Errorf("STUN listener stopped: %w", stun.Err())
		case <-ticker.C:
			logStats("statistics")
		}
	}
}

func run() int {
	cfg, err := parseArgs(os.Args[1:], os.Getenv("CIVLINK_RELAY_TOKEN"), os.Stderr)
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	if cfg.showVersion {
		fmt.Println("civlink-relay", version)
		return 0
	}

	if err := cfg.applyCloudEnv(os.Getenv("CIVLINK_CLOUD_ADMIN")); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := serve(ctx, cfg, logger); err != nil {
		logger.Error("service failed", "error", err)
		return 1
	}
	return 0
}

func main() { os.Exit(run()) }
