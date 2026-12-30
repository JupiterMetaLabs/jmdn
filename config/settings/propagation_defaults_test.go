package settings

import (
	"testing"

	"github.com/spf13/viper"
)

// Gossip-only block propagation and certificate-only finalize are the default,
// in the compiled defaults and in every shipped yaml.
func TestPropagationDefaults(t *testing.T) {
	d := DefaultConfig()
	if d.Consensus.P2P != 0 || !d.Consensus.Flags.FinalizeCertOnly {
		t.Fatalf("defaults: p2p=%d finalize_cert_only=%v, want 0 and true", d.Consensus.P2P, d.Consensus.Flags.FinalizeCertOnly)
	}
	for _, name := range []string{"jmdn_default.yaml", "jmdn_exchange.yaml", "jmdn_testnet.yaml"} {
		v := viper.New()
		setDefaults(v)
		v.SetConfigFile(repoFile(t, name))
		if err := v.ReadInConfig(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var cfg NodeConfig
		if err := v.Unmarshal(&cfg); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if cfg.Consensus.P2P != 0 || !cfg.Consensus.Flags.FinalizeCertOnly {
			t.Fatalf("%s: p2p=%d finalize_cert_only=%v, want 0 and true", name, cfg.Consensus.P2P, cfg.Consensus.Flags.FinalizeCertOnly)
		}
	}
}

// A jmdn.yaml made from a template before v3.0.0-rc.3 lists
// finalize_cert_only: false and no p2p key. With this build it loads as p2p 0
// with finalize_cert_only off: gossip plus the full block sent directly to the
// committee (messaging.TestFinalize_CommitteeAlwaysGetsDirectCopy).
func TestPropagationFromEarlierTemplate(t *testing.T) {
	cfg := loadFromTempConfig(t, "consensus:\n  flags:\n    block_gossip: true\n    finalize_cert_only: false\n")
	if cfg.Consensus.P2P != 0 || cfg.Consensus.Flags.FinalizeCertOnly || !cfg.Consensus.Flags.BlockGossip {
		t.Fatalf("earlier template: p2p=%d finalize_cert_only=%v block_gossip=%v, want 0, false, true",
			cfg.Consensus.P2P, cfg.Consensus.Flags.FinalizeCertOnly, cfg.Consensus.Flags.BlockGossip)
	}
}
