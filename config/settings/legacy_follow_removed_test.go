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

// consensus.legacy_follow.enabled goes through the removed-key check: every
// spelling of the key counts, a value that is not off refuses the start, the
// off value starts with one warning, and the variable keeps the semantics of
// the release that removed the mode (empty is not off; surrounding spaces are
// trimmed).
func TestLegacyFollowEnabled_RemovedKeyRule(t *testing.T) {
	for name, body := range map[string]string{
		"dotted true":       "consensus.legacy_follow.enabled: true\n",
		"mixed case true":   "Consensus:\n  Legacy_Follow:\n    Enabled: true\n",
		"unparsable string": "consensus:\n  legacy_follow:\n    enabled: yes-please\n",
	} {
		t.Run(name, func(t *testing.T) {
			err := loadErrFromTempConfig(t, body)
			if err == nil || !strings.Contains(err.Error(), legacyFollowEnabledKey+" in ") || !strings.Contains(err.Error(), "legacy follow mode was removed") {
				t.Fatalf("want a refusal naming %s, got %v", legacyFollowEnabledKey, err)
			}
		})
	}
	for _, v := range []string{"", " ", "0x0"} {
		t.Run("env="+v, func(t *testing.T) {
			t.Setenv(legacyFollowEnabledEnv, v)
			if err := loadErrFromTempConfig(t, "consensus:\n  reward_split_from_height: 0\n"); err == nil || !strings.Contains(err.Error(), legacyFollowEnabledEnv) {
				t.Fatalf("env %q: want a refusal naming %s, got %v", v, legacyFollowEnabledEnv, err)
			}
		})
	}
	for name, c := range map[string]struct{ env, body, where string }{
		"yaml false":         {"", "consensus:\n  legacy_follow:\n    enabled: false\n    main_sequencer: \"\"\n", "jmdn.yaml)"},
		"yaml null":          {"", "consensus:\n  legacy_follow:\n    enabled:\n", "jmdn.yaml)"},
		"dotted false":       {"", "consensus.legacy_follow.enabled: false\n", "jmdn.yaml)"},
		"env false, spaces":  {" false ", "consensus:\n  reward_split_from_height: 0\n", "(set in environment variable " + legacyFollowEnabledEnv + ")"},
		"env and yaml false": {"FALSE", "consensus:\n  legacy_follow:\n    enabled: false\n", "jmdn.yaml and environment variable " + legacyFollowEnabledEnv + ")"},
	} {
		t.Run(name, func(t *testing.T) {
			if c.env != "" {
				t.Setenv(legacyFollowEnabledEnv, c.env)
			}
			loadFromTempConfig(t, c.body)
			w := LoadWarnings()
			if len(w) != 1 || !strings.Contains(w[0], legacyFollowEnabledKey+" is removed and ignored") || !strings.Contains(w[0], c.where) {
				t.Fatalf("want one warning for %s naming %q, got %q", legacyFollowEnabledKey, c.where, w)
			}
		})
	}
	// The rest of the block alone is not the key: no warning.
	loadFromTempConfig(t, "consensus:\n  legacy_follow:\n    main_sequencer: \"\"\n    until_height: 0\n")
	if w := LoadWarnings(); len(w) != 0 {
		t.Fatalf("warnings without the removed key: %q", w)
	}
}
