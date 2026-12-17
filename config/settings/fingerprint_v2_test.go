package settings

import (
	"testing"

	"github.com/spf13/viper"
)

// The v2 fingerprint shadow mode defaults off, in code and in
// jmdn_default.yaml.
func TestStateFingerprintV2Shadow_DefaultOff(t *testing.T) {
	if DefaultConfig().Consensus.StateFingerprintV2Shadow {
		t.Fatal("shadow mode must default off")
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
	if cfg.Consensus.StateFingerprintV2Shadow {
		t.Fatal("jmdn_default.yaml must ship shadow mode off")
	}
}
