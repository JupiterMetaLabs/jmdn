package settings

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// loadErrFromTempConfig is loadFromTempConfig for a config Load must refuse.
func loadErrFromTempConfig(t *testing.T, body string) error {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "jmdn.yaml"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chdir(wd)
		globalCfg = nil
	})
	_, err = Load()
	return err
}

func TestRewardSplitFromHeight_DefaultOff(t *testing.T) {
	if DefaultConfig().Consensus.RewardSplitFromHeight != 0 {
		t.Fatal("the code default must stay 0 (off)")
	}
	globalCfg = nil
	if RewardSplitFromHeight() != 0 {
		t.Fatal("before Load the helper must return 0")
	}
	cfg := loadFromTempConfig(t, "consensus:\n  tx_gas_rules_height: 0\n")
	if cfg.Consensus.RewardSplitFromHeight != 0 || RewardSplitFromHeight() != 0 {
		t.Fatal("a config without the key must leave the split off")
	}
}

func TestRewardSplitFromHeight_LoadFromYAML(t *testing.T) {
	cfg := loadFromTempConfig(t, "consensus:\n  reward_split_from_height: 31000\n")
	if cfg.Consensus.RewardSplitFromHeight != 31000 || RewardSplitFromHeight() != 31000 {
		t.Fatalf("yaml value not loaded: %d", cfg.Consensus.RewardSplitFromHeight)
	}
}

func TestRewardSplitFromHeight_EnvOverride(t *testing.T) {
	t.Setenv("JMDN_CONSENSUS_REWARD_SPLIT_FROM_HEIGHT", "42000")
	cfg := loadFromTempConfig(t, "consensus:\n  reward_split_from_height: 31000\n")
	if cfg.Consensus.RewardSplitFromHeight != 42000 {
		t.Fatalf("env override not applied: %d", cfg.Consensus.RewardSplitFromHeight)
	}
}

// The removed boolean must stop the node when it asks for the split (true, or
// any value that is not off), in the file or in the environment, and the
// message must name the replacement.
func TestRemovedRewardSplitEnabled_OnRefusesToLoad(t *testing.T) {
	for _, v := range []string{"true", "1", `"yes"`} {
		err := loadErrFromTempConfig(t, "consensus:\n  reward_split_enabled: "+v+"\n")
		if err == nil || !strings.Contains(err.Error(), "consensus.reward_split_enabled") || !strings.Contains(err.Error(), "consensus.reward_split_from_height") {
			t.Fatalf("yaml reward_split_enabled: %s: want a refusal naming both keys, got %v", v, err)
		}
	}
	for _, v := range []string{"true", "TRUE", "1", "yes", " false"} {
		t.Run("env="+v, func(t *testing.T) {
			t.Setenv("JMDN_CONSENSUS_REWARD_SPLIT_ENABLED", v)
			err := loadErrFromTempConfig(t, "consensus:\n  reward_split_from_height: 0\n")
			if err == nil || !strings.Contains(err.Error(), "JMDN_CONSENSUS_REWARD_SPLIT_ENABLED") || !strings.Contains(err.Error(), "consensus.reward_split_from_height") {
				t.Fatalf("env %q: want a refusal naming the variable and the new key, got %v", v, err)
			}
		})
	}
	// An off value in one place does not hide an on value in the other.
	t.Run("env=false,yaml=true", func(t *testing.T) {
		t.Setenv("JMDN_CONSENSUS_REWARD_SPLIT_ENABLED", "false")
		if err := loadErrFromTempConfig(t, "consensus:\n  reward_split_enabled: true\n"); err == nil || !strings.Contains(err.Error(), "consensus.reward_split_enabled in ") {
			t.Fatalf("yaml true with env false: want the file refusal, got %v", err)
		}
	})
	t.Run("env=true,yaml=null", func(t *testing.T) {
		t.Setenv("JMDN_CONSENSUS_REWARD_SPLIT_ENABLED", "true")
		if err := loadErrFromTempConfig(t, "consensus:\n  reward_split_enabled:\n"); err == nil || !strings.Contains(err.Error(), "JMDN_CONSENSUS_REWARD_SPLIT_ENABLED") {
			t.Fatalf("env true with yaml null: want the env refusal, got %v", err)
		}
	})
	t.Run("env=true,yaml=false", func(t *testing.T) {
		t.Setenv("JMDN_CONSENSUS_REWARD_SPLIT_ENABLED", "true")
		if err := loadErrFromTempConfig(t, "consensus:\n  reward_split_enabled: false\n"); err == nil || !strings.Contains(err.Error(), "JMDN_CONSENSUS_REWARD_SPLIT_ENABLED") {
			t.Fatalf("env true with yaml false: want the env refusal, got %v", err)
		}
	})
	// A refused config leaves no warning behind from an earlier Load.
	if w := LoadWarnings(); len(w) != 0 {
		t.Fatalf("warnings after a refused Load: %q", w)
	}
}

// At its old off value (false, 0, an empty string, no value, or an empty
// variable) the removed key
// behaves exactly like this release, so the node starts with the split off and
// Load returns one warning that names the key, where it is set, and the
// replacement.
func TestRemovedRewardSplitEnabled_OffStartsWithWarning(t *testing.T) {
	check := func(t *testing.T, cfg *NodeConfig, where string) {
		t.Helper()
		if cfg.Consensus.RewardSplitFromHeight != 0 {
			t.Fatalf("split height %d, want 0", cfg.Consensus.RewardSplitFromHeight)
		}
		w := LoadWarnings()
		if len(w) != 1 {
			t.Fatalf("want one warning, got %q", w)
		}
		for _, s := range []string{"consensus.reward_split_enabled is removed and ignored", where, "consensus.reward_split_from_height"} {
			if !strings.Contains(w[0], s) {
				t.Fatalf("warning %q does not contain %q", w[0], s)
			}
		}
	}
	// "" and ~ are a key with no value (null), which viper's InConfig does
	// not report; it must warn like false.
	for _, v := range []string{"false", "0", `""`, "", "~", "null"} {
		t.Run("yaml="+v, func(t *testing.T) {
			cfg := loadFromTempConfig(t, "consensus:\n  reward_split_enabled: "+v+"\n")
			check(t, cfg, "jmdn.yaml")
		})
	}
	for _, v := range []string{"false", "FALSE", "0", ""} {
		t.Run("env="+v, func(t *testing.T) {
			t.Setenv("JMDN_CONSENSUS_REWARD_SPLIT_ENABLED", v)
			cfg := loadFromTempConfig(t, "consensus:\n  reward_split_from_height: 0\n")
			check(t, cfg, "environment variable JMDN_CONSENSUS_REWARD_SPLIT_ENABLED")
		})
	}
	t.Run("env=false,yaml=false", func(t *testing.T) {
		t.Setenv("JMDN_CONSENSUS_REWARD_SPLIT_ENABLED", "false")
		cfg := loadFromTempConfig(t, "consensus:\n  reward_split_enabled: false\n")
		check(t, cfg, "jmdn.yaml and environment variable JMDN_CONSENSUS_REWARD_SPLIT_ENABLED")
	})
	t.Run("env=false,yaml=null", func(t *testing.T) {
		t.Setenv("JMDN_CONSENSUS_REWARD_SPLIT_ENABLED", "false")
		cfg := loadFromTempConfig(t, "consensus:\n  reward_split_enabled:\n")
		check(t, cfg, "jmdn.yaml and environment variable JMDN_CONSENSUS_REWARD_SPLIT_ENABLED")
	})
	// A null key and a null consensus section are not the key: no warning.
	for name, body := range map[string]string{
		"null section": "consensus:\n",
		"other key":    "consensus:\n  reward_split_from_height:\n",
	} {
		t.Run(name, func(t *testing.T) {
			loadFromTempConfig(t, body)
			if w := LoadWarnings(); len(w) != 0 {
				t.Fatalf("warnings without the removed key: %q", w)
			}
		})
	}
	// A non-zero split height is still refused next to the ignored key.
	t.Run("yaml=false,height=31000", func(t *testing.T) {
		cfg := loadFromTempConfig(t, "consensus:\n  reward_split_enabled: false\n  reward_split_from_height: 31000\n")
		if cfg.Consensus.RewardSplitFromHeight != 31000 {
			t.Fatalf("split height %d, want 31000 (refused later by the boot check)", cfg.Consensus.RewardSplitFromHeight)
		}
	})
	// Without the key, Load warns about nothing.
	loadFromTempConfig(t, "consensus:\n  reward_split_from_height: 0\n")
	if w := LoadWarnings(); len(w) != 0 {
		t.Fatalf("warnings without the removed key: %q", w)
	}
}
