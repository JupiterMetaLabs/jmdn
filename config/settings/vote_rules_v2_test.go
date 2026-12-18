package settings

import (
	"testing"

	"github.com/spf13/viper"
)

// W2 vote rules default off (0), in code and in jmdn_default.yaml.
func TestVoteRulesV2FromHeight_DefaultOff(t *testing.T) {
	if DefaultConfig().Consensus.VoteRulesV2FromHeight != 0 {
		t.Fatal("vote rules v2 must default off")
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
	if cfg.Consensus.VoteRulesV2FromHeight != 0 {
		t.Fatal("jmdn_default.yaml must ship vote rules v2 off")
	}
}
