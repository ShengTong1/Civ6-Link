// Command civlink-relay runs the CivLink CVLR v2 UDP relay.
package main

import (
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
	"syscall"
	"time"
)

var version = "dev" // Set by the release build.

type settings struct {
	relayBind   string
	adminListen string
	showVersion bool
	cloud       cloudrelay.ServerConfig
}

func parseArgs(args []string, output io.Writer) (settings, error) {
	var cfg settings
	flags := flag.NewFlagSet("civlink-relay", flag.ContinueOnError)
	flags.SetOutput(output)
	flags.StringVar(&cfg.relayBind, "relay-bind", cloudrelay.DefaultBind, "CVLR v2 UDP IP:port")
	flags.StringVar(&cfg.adminListen, "admin-listen", "", "loopback IP:port for the read-only management interface (default off)")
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
	if _, err := netip.ParseAddrPort(cfg.relayBind); err != nil {
		return cfg, errors.New("--relay-bind requires an IP and numeric port in 0..65535")
	}
	if cfg.adminListen != "" {
		if _, err := cloudrelay.AdminLocalAddr(cfg.adminListen); err != nil {
			return cfg, err
		}
	}
	return cfg, nil
}

func (cfg *settings) applyCloudEnv(value string) error {
	key, err := cloudrelay.ParseCredential(value)
	if err != nil {
		return errors.New("set CIVLINK_CLOUD_ADMIN to a nonzero 32-byte hex credential")
	}
	cfg.cloud.Admin = key
	return nil
}

func serve(ctx context.Context, cfg settings, logger *slog.Logger) error {
	cloud, err := cloudrelay.NewServer(cfg.cloud)
	if err != nil {
		return err
	}
	listener, err := cloud.Listen(cfg.relayBind)
	if err != nil {
		return fmt.Errorf("listen CVLR v2: %w", err)
	}
	defer listener.Close()
	logger.Info("listening", "version", version, "relay_udp", listener.LocalAddr().String(),
		"cloud_v2", "plaintext, unencrypted / 明文未加密")
	var admin *cloudrelay.AdminServer
	if cfg.adminListen != "" {
		admin, err = cloud.ListenAdmin(cfg.adminListen, cloudrelay.AdminOptions{Version: version, Audit: logger})
		if err != nil {
			return fmt.Errorf("listen management interface: %w", err)
		}
		logger.Info("management interface listening", "admin_http", admin.LocalAddr().String(), "read_only", true)
	}
	stopAdmin := func() {
		if admin == nil {
			return
		}
		shutdown, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = admin.Close(shutdown)
	}
	defer stopAdmin()

	logStats := func(message string) {
		logger.Info(message, "cloud_v2", cloud.Snapshot())
	}
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			listener.Close()
			stopAdmin()
			logStats("stopped")
			return nil
		case <-listener.Done():
			return fmt.Errorf("CVLR v2 listener stopped: %w", listener.Err())
		case <-ticker.C:
			logStats("statistics")
		}
	}
}

func run() int {
	if len(os.Args) > 1 && os.Args[1] == "rooms" {
		return runRooms(os.Args[2:], os.Stdout, os.Stderr)
	}
	cfg, err := parseArgs(os.Args[1:], os.Stderr)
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
