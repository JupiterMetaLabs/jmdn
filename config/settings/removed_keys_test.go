package settings

import (
	"os"
	"path/filepath"
	"testing"
)

// An operator's jmdn.yaml written for an older release can still carry keys of
// the removed gETH gRPC server: ports.geth, binds.geth and a
// security.services.eth_grpc policy. Load must accept them, ignore them, and
// keep loading the rest of the file; the leftover policy must not count as a
// gatekeeper service in the posture check, even on a public bind.
func TestLoad_RemovedGethGRPCKeysAreIgnored(t *testing.T) {
	dir := t.TempDir()
	yaml := `
ports:
  geth: 15054
  facade: 8645
  smart: 15056
binds:
  geth: "0.0.0.0"
  facade: "127.0.0.1"
security:
  strict_posture: true
  services:
    eth_grpc:
      tls: true
      auth_type: "mtls"
      rate_limit: 0
      burst: 0
`
	if err := os.WriteFile(filepath.Join(dir, "jmdn.yaml"), []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	wd, _ := os.Getwd()
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(wd) })

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load with removed gETH gRPC keys: %v", err)
	}
	if cfg.Ports.Facade != 8645 || cfg.Ports.Smart != 15056 || cfg.Binds.Facade != "127.0.0.1" {
		t.Fatalf("keys next to the removed ones were not loaded: ports=%+v binds=%+v", cfg.Ports, cfg.Binds)
	}
	for _, v := range cfg.InsecurePublicServices() {
		if v.Service == "eth_grpc" {
			t.Fatalf("removed eth_grpc service flagged by the posture check: %v", v)
		}
	}
	if err := cfg.ValidateSecurityPosture(); err != nil {
		t.Fatalf("posture check with removed gETH gRPC keys: %v", err)
	}
}
