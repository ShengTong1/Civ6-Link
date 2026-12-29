//go:build windows

package ui

import (
	"civlink/core/relay"
	"os"
	"testing"
)

// TestCloudConfigFromTransport builds an inject.Config from a live ICRL transport
// and verifies the cloud fields flow through the UI layer.
func TestCloudConfigFromTransport(t *testing.T) {
	params, err := relay.NewSessionParams(3, uint32(os.Getpid()))
	if err != nil {
		t.Fatal(err)
	}
	tr, err := relay.OpenLocalTransport(relay.LocalTransportConfig{GamePID: uint32(os.Getpid()), Params: params})
	if err != nil {
		t.Fatal(err)
	}
	defer tr.Close()

	cfg, err := buildCloudInjectConfig(true, tr.Params())
	if err != nil {
		t.Fatalf("cloudConfig: %v", err)
	}
	if !cfg.IsCloud() || cfg.Role != "host" || cfg.RelayPipe != params.Pipe ||
		cfg.RelayLocalNonce != params.NonceHex() || cfg.RelayGeneration != 3 || cfg.RelayBrokerPID != uint32(os.Getpid()) {
		t.Fatalf("cloud config mismatch: %+v", cfg)
	}
	if cfg.NICPolicy != "auto" || cfg.NICAdapterID != "" || cfg.NICIPv4 != "" || cfg.NICIPv6 != "" || cfg.EnableP2P {
		t.Fatal("cloud config must use Auto and disable P2P")
	}

	// Guest role maps to client.

	cfg, err = buildCloudInjectConfig(false, tr.Params())
	if err != nil || cfg.Role != "client" || cfg.NICPolicy != "auto" {
		t.Fatalf("guest config: %+v %v", cfg, err)
	}
}
