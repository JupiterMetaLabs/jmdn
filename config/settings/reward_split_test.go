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

// The removed boolean must stop the node whatever its value, in the file or
// in the environment, and the message must name the replacement.
func TestRemovedRewardSplitEnabled_RefusesToLoad(t *testing.T) {
	for _, v := range []string{"true", "false"} {
		err := loadErrFromTempConfig(t, "consensus:\n  reward_split_enabled: "+v+"\n")
		if err == nil || !strings.Contains(err.Error(), "consensus.reward_split_enabled") || !strings.Contains(err.Error(), "consensus.reward_split_from_height") {
			t.Fatalf("yaml reward_split_enabled: %s: want a refusal naming both keys, got %v", v, err)
		}
	}
	for _, v := range []string{"true", "false", ""} {
		t.Run("env="+v, func(t *testing.T) {
			t.Setenv("JMDN_CONSENSUS_REWARD_SPLIT_ENABLED", v)
			err := loadErrFromTempConfig(t, "consensus:\n  reward_split_from_height: 0\n")
			if err == nil || !strings.Contains(err.Error(), "JMDN_CONSENSUS_REWARD_SPLIT_ENABLED") || !strings.Contains(err.Error(), "consensus.reward_split_from_height") {
				t.Fatalf("env %q: want a refusal naming the variable and the new key, got %v", v, err)
			}
		})
	}
}
