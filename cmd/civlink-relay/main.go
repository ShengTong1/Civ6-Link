// Command civlink-relay runs the CivLink B-line relay and STUN listeners.
package main

import (
	"civlink/core/bridge"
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
}

func parseArgs(args []string, envToken string, output io.Writer) (settings, error) {
	var cfg settings
	flags := flag.NewFlagSet("civlink-relay", flag.ContinueOnError)
	flags.SetOutput(output)
	flags.StringVar(&cfg.relayBind, "relay-bind", fmt.Sprintf("0.0.0.0:%d", bridge.CloudRelayPort), "CVLR UDP IP:port, or off")
	flags.StringVar(&cfg.stunBind, "stun-bind", "0.0.0.0:3478", "STUN UDP IP:port, or off")
	token := flags.String("token", "", "nonzero decimal uint64; defaults to CIVLINK_RELAY_TOKEN")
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
	return cfg, nil
}

func serve(ctx context.Context, cfg settings, logger *slog.Logger) error {
	var relay *bridge.RelayServer
	var stun *bridge.STUNServer
	var relayDone, stunDone <-chan struct{}
	if cfg.relayBind != "off" {
		var err error
		relay, err = bridge.StartRelay(cfg.relayBind, cfg.token)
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
	logger.Info("listening", "version", version, "relay_udp", relayAddr, "stun_udp", stunAddr)

	logStats := func(message string) {
		var forwarded, dropped, registered, replies uint64
		if relay != nil {
			forwarded, dropped, registered = relay.Stats()
		}
		if stun != nil {
			replies = stun.Replies()
		}
		logger.Info(message, "relay_forwarded", forwarded, "relay_dropped", dropped, "relay_registrations", registered, "stun_replies", replies)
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
