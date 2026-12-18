package settings

import (
	"testing"
	"time"

	"github.com/spf13/viper"
)

// W3: reuse_round_setup defaults off and the trigger dial bound to today's
// 5 s, in code and in jmdn_default.yaml.
func TestRoundSetupSettings_YAMLMatchesDefaults(t *testing.T) {
	d := DefaultConfig().Consensus
	if d.ReuseRoundSetup || d.VoteTriggerDialTimeout != 5*time.Second {
		t.Fatalf("defaults changed: reuse=%v dial=%v", d.ReuseRoundSetup, d.VoteTriggerDialTimeout)
	}
	v := viper.New()
	v.SetConfigFile(repoFile(t, "jmdn_default.yaml"))
	if err := v.ReadInConfig(); err != nil {
		t.Fatal(err)
	}
	var cfg NodeConfig
	if err := v.Unmarshal(&cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Consensus.ReuseRoundSetup != d.ReuseRoundSetup || cfg.Consensus.VoteTriggerDialTimeout != d.VoteTriggerDialTimeout {
		t.Fatalf("jmdn_default.yaml: reuse=%v dial=%v, want the defaults", cfg.Consensus.ReuseRoundSetup, cfg.Consensus.VoteTriggerDialTimeout)
	}
}
