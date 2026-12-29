package settings

import (
	"strings"
	"testing"
)

// Legacy follow mode switched on, in the file or the environment, stops the
// node; the block with enabled: false (as earlier shipped files had it) loads.
func TestLegacyFollowEnabledRefusesToLoad(t *testing.T) {
	err := loadErrFromTempConfig(t, "consensus:\n  legacy_follow:\n    enabled: true\n    main_sequencer: \"\"\n")
	if err == nil || !strings.Contains(err.Error(), legacyFollowEnabledKey) {
		t.Fatalf("enabled: true in yaml: want a refusal naming %s, got %v", legacyFollowEnabledKey, err)
	}
	for _, v := range []string{"true", "1", "yes-please"} {
		t.Run("env="+v, func(t *testing.T) {
			t.Setenv(legacyFollowEnabledEnv, v)
			err := loadErrFromTempConfig(t, "consensus:\n  reward_split_from_height: 0\n")
			if err == nil || !strings.Contains(err.Error(), legacyFollowEnabledEnv) {
				t.Fatalf("env %q: want a refusal naming %s, got %v", v, legacyFollowEnabledEnv, err)
			}
		})
	}
}

func TestLegacyFollowDisabledStillLoads(t *testing.T) {
	loadFromTempConfig(t, "consensus:\n  legacy_follow:\n    enabled: false\n    main_sequencer: \"\"\n    until_height: 0\n    catch_up_interval: 30s\n")
	t.Setenv(legacyFollowEnabledEnv, "false")
	loadFromTempConfig(t, "consensus:\n  reward_split_from_height: 0\n")
}
