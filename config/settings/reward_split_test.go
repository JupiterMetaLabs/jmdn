package settings

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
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

// Load honours a key written nested, dotted at the top level, or in any letter
// case, so the removed key must be found in each of those forms. This pins the
// forms TestRemovedRewardSplitEnabled_EveryForm relies on to Load's own reading
// of a live key.
func TestRewardSplitFromHeight_FileFormsLoadHonours(t *testing.T) {
	for name, body := range map[string]string{
		"nested":                "consensus:\n  reward_split_from_height: 5\n",
		"dotted":                "consensus.reward_split_from_height: 5\n",
		"dotted+section":        "consensus:\n  tx_gas_rules_height: 0\nconsensus.reward_split_from_height: 5\n",
		"nested upper":          "CONSENSUS:\n  REWARD_SPLIT_FROM_HEIGHT: 5\n",
		"dotted mixed":          "Consensus.Reward_Split_From_Height: 5\n",
		"section mixed":         "Consensus:\n  reward_split_from_height: 5\n",
		"leaf mixed":            "consensus:\n  Reward_Split_From_Height: 5\n",
		"dotted upper":          "CONSENSUS.REWARD_SPLIT_FROM_HEIGHT: 5\n",
		"dotted, section after": "consensus.reward_split_from_height: 5\nconsensus:\n  tx_gas_rules_height: 0\n",
	} {
		t.Run(name, func(t *testing.T) {
			if got := loadFromTempConfig(t, body).Consensus.RewardSplitFromHeight; got != 5 {
				t.Fatalf("Load read reward_split_from_height=%d from %q, want 5", got, body)
			}
		})
	}
	// viper reads only the upper-case variable name.
	t.Run("env lower-case name", func(t *testing.T) {
		t.Setenv("jmdn_consensus_reward_split_from_height", "5")
		if got := loadFromTempConfig(t, "consensus:\n  tx_gas_rules_height: 0\n").Consensus.RewardSplitFromHeight; got != 0 {
			t.Fatalf("Load read a lower-case variable name: %d", got)
		}
	})
}

// Every occurrence of the removed key counts, in every form Load honours: one
// that is not off refuses the start whatever the others hold, and when all are
// off the node starts with exactly one warning naming where the key is set.
func TestRemovedRewardSplitEnabled_EveryForm(t *testing.T) {
	const (
		refuseFile = "refuse file"
		refuseEnv  = "refuse env"
		refuseDup  = "refuse duplicate"
		warnFile   = "warn file"
		warnBoth   = "warn file and env"
		none       = "no warning"
	)
	cases := []struct {
		name, env, body, want string
	}{
		// Dotted at the top level.
		{"dotted=true", "", "consensus.reward_split_enabled: true\n", refuseFile},
		{"dotted=yes", "", "consensus.reward_split_enabled: \"yes\"\n", refuseFile},
		{"dotted=true,section", "", "consensus:\n  reward_split_from_height: 0\nconsensus.reward_split_enabled: true\n", refuseFile},
		{"dotted=false", "", "consensus.reward_split_enabled: false\n", warnFile},
		{"dotted=0", "", "consensus.reward_split_enabled: 0\n", warnFile},
		{"dotted=null", "", "consensus.reward_split_enabled:\n", warnFile},
		{"dotted=~", "", "consensus.reward_split_enabled: ~\n", warnFile},
		// Nested and dotted together, in both orders in the file: one setting
		// written twice, refused whatever the values (TestLoad_RefusesDuplicateSettings).
		{"nested=true,dotted=false", "", "consensus:\n  reward_split_enabled: true\nconsensus.reward_split_enabled: false\n", refuseDup},
		{"dotted=false,nested=true", "", "consensus.reward_split_enabled: false\nconsensus:\n  reward_split_enabled: true\n", refuseDup},
		{"nested=false,dotted=true", "", "consensus:\n  reward_split_enabled: false\nconsensus.reward_split_enabled: true\n", refuseDup},
		{"dotted=true,nested=false", "", "consensus.reward_split_enabled: true\nconsensus:\n  reward_split_enabled: false\n", refuseDup},
		{"nested=null,dotted=true", "", "consensus:\n  reward_split_enabled:\nconsensus.reward_split_enabled: true\n", refuseDup},
		{"nested=false,dotted=false", "", "consensus:\n  reward_split_enabled: false\nconsensus.reward_split_enabled: false\n", refuseDup},
		{"nested=null,dotted=false", "", "consensus:\n  reward_split_enabled:\nconsensus.reward_split_enabled: false\n", refuseDup},
		// Letter case.
		{"upper nested=true", "", "CONSENSUS:\n  REWARD_SPLIT_ENABLED: true\n", refuseFile},
		{"mixed dotted=true", "", "Consensus.Reward_Split_Enabled: true\n", refuseFile},
		{"mixed leaf=true", "", "consensus:\n  Reward_Split_Enabled: true\n", refuseFile},
		{"upper nested=false", "", "CONSENSUS:\n  REWARD_SPLIT_ENABLED: false\n", warnFile},
		{"mixed dotted=null", "", "Consensus.Reward_Split_Enabled:\n", warnFile},
		// Two case variants in one file: viper keeps only one of them, so the
		// file is refused whatever they hold (TestLoad_RefusesDuplicateSettings).
		{"consensus=false,Consensus=true", "", "consensus:\n  reward_split_enabled: false\nConsensus:\n  reward_split_enabled: true\n", refuseDup},
		{"Consensus=true,consensus=false", "", "Consensus:\n  reward_split_enabled: true\nconsensus:\n  reward_split_enabled: false\n", refuseDup},
		{"consensus=true,Consensus=false", "", "consensus:\n  reward_split_enabled: true\nConsensus:\n  reward_split_enabled: false\n", refuseDup},
		{"leaf=false,LEAF=true", "", "consensus:\n  reward_split_enabled: false\n  REWARD_SPLIT_ENABLED: true\n", refuseDup},
		{"leaf=true,LEAF=false", "", "consensus:\n  reward_split_enabled: true\n  REWARD_SPLIT_ENABLED: false\n", refuseDup},
		{"consensus=false,Consensus=false", "", "consensus:\n  reward_split_enabled: false\nConsensus:\n  reward_split_enabled: false\n", refuseDup},
		// A section that also has a non-string key decodes as map[any]any.
		{"section with a numeric key, true", "", "consensus:\n  1: x\n  reward_split_enabled: true\n", refuseFile},
		{"section with a numeric key, false", "", "consensus:\n  1: x\n  reward_split_enabled: false\n", warnFile},
		// With the environment variable.
		{"env=false,dotted=true", "false", "consensus.reward_split_enabled: true\n", refuseFile},
		{"env=true,dotted=false", "true", "consensus.reward_split_enabled: false\n", refuseEnv},
		{"env=true,dotted=null", "true", "consensus.reward_split_enabled:\n", refuseEnv},
		{"env=false,dotted=false", "false", "consensus.reward_split_enabled: false\n", warnBoth},
		{"env=False,dotted=null", "False", "consensus.reward_split_enabled:\n", warnBoth},
		{"env=false,nested=false,dotted=false", "false", "consensus:\n  reward_split_enabled: false\nconsensus.reward_split_enabled: false\n", refuseDup},
		{"env=fAlSe", "fAlSe", "consensus:\n  reward_split_from_height: 0\n", refuseEnv},
		// Not the key.
		{"dotted other key", "", "consensus.reward_split_from_height: 0\n", none},
		{"dotted prefix only", "", "consensus.reward_split: true\nconsensus.reward_split_enabled_x: true\n", none},
		{"leaf at top level", "", "reward_split_enabled: true\n", none},
		{"under another section", "", "network:\n  reward_split_enabled: true\n", none},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.env != "" {
				t.Setenv("JMDN_CONSENSUS_REWARD_SPLIT_ENABLED", c.env)
			}
			switch c.want {
			case refuseDup:
				if err := loadErrFromTempConfig(t, c.body); err == nil || !strings.Contains(err.Error(), "both set consensus") {
					t.Fatalf("want a refusal for one setting written twice, got %v", err)
				}
			case refuseFile, refuseEnv:
				err := loadErrFromTempConfig(t, c.body)
				want := "consensus.reward_split_enabled in "
				if c.want == refuseEnv {
					want = "environment variable JMDN_CONSENSUS_REWARD_SPLIT_ENABLED (consensus.reward_split_enabled) is no longer supported"
				}
				if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "consensus.reward_split_from_height") {
					t.Fatalf("want a refusal containing %q, got %v", want, err)
				}
				if w := LoadWarnings(); len(w) != 0 {
					t.Fatalf("warnings after a refused Load: %q", w)
				}
			case none:
				loadFromTempConfig(t, c.body)
				if w := LoadWarnings(); len(w) != 0 {
					t.Fatalf("warnings without the removed key: %q", w)
				}
			default:
				cfg := loadFromTempConfig(t, c.body)
				if cfg.Consensus.RewardSplitFromHeight != 0 {
					t.Fatalf("split height %d, want 0", cfg.Consensus.RewardSplitFromHeight)
				}
				w := LoadWarnings()
				if len(w) != 1 {
					t.Fatalf("want one warning, got %q", w)
				}
				where := "(set in " + filepath.Join(mustGetwd(t), "jmdn.yaml") + ")"
				if c.want == warnBoth {
					where = "(set in " + filepath.Join(mustGetwd(t), "jmdn.yaml") + " and environment variable JMDN_CONSENSUS_REWARD_SPLIT_ENABLED)"
				}
				for _, s := range []string{"consensus.reward_split_enabled is removed and ignored", where, "consensus.reward_split_from_height"} {
					if !strings.Contains(w[0], s) {
						t.Fatalf("warning %q does not contain %q", w[0], s)
					}
				}
			}
		})
	}
	// viper reads only the upper-case variable name, so a lower-case one is
	// not the key either.
	t.Run("env lower-case name", func(t *testing.T) {
		t.Setenv("jmdn_consensus_reward_split_enabled", "true")
		loadFromTempConfig(t, "consensus:\n  reward_split_from_height: 0\n")
		if w := LoadWarnings(); len(w) != 0 {
			t.Fatalf("warnings without the removed key: %q", w)
		}
	})
}

// TestAppendKeyValues checks the occurrence collector directly on a file read
// by readConfigFile: every form, one value each, and nothing for no file.
func TestAppendKeyValues(t *testing.T) {
	if raw, err := readConfigFile(""); err != nil || raw != nil {
		t.Fatalf("no file: got %v, %v", raw, err)
	}
	if vals := appendKeyValues(nil, map[string]any(nil), "consensus.reward_split_enabled"); vals != nil {
		t.Fatalf("no file: got values %v", vals)
	}
	path := filepath.Join(t.TempDir(), "jmdn.yaml")
	body := "consensus:\n  reward_split_enabled: true\n  REWARD_SPLIT_ENABLED:\n" +
		"Consensus:\n  Reward_Split_Enabled: 0\n" +
		"consensus.reward_split_enabled: false\nCONSENSUS.REWARD_SPLIT_ENABLED: \"\"\n" +
		"network:\n  reward_split_enabled: true\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	raw, err := readConfigFile(path)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int{}
	for _, v := range appendKeyValues(nil, raw, "consensus.reward_split_enabled") {
		got[fmt.Sprintf("%T:%v", v, v)]++
	}
	want := map[string]int{"bool:true": 1, "<nil>:<nil>": 1, "int:0": 1, "bool:false": 1, "string:": 1}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("values %v, want %v", got, want)
	}
}

func mustGetwd(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	return wd
}
