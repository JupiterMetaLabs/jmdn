package settings

import (
	"testing"

	"github.com/spf13/viper"
)

// The W2 growing committee defaults off (0), in code and in jmdn_default.yaml.
func TestCommitteeGrowthFromHeight_DefaultOff(t *testing.T) {
	if DefaultConfig().Consensus.CommitteeGrowthFromHeight != 0 {
		t.Fatal("committee growth must default off")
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
	if cfg.Consensus.CommitteeGrowthFromHeight != 0 {
		t.Fatal("jmdn_default.yaml must ship committee growth off")
	}
}
