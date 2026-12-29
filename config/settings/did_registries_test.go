package settings

import (
	"strings"
	"testing"

	"github.com/spf13/viper"
)

func TestValidateDIDRegistries(t *testing.T) {
	ok := []map[string]string{
		nil,
		{},
		{"superj": "0xfB8496d86F2bD5B950dBf3134C39c3B70F8877F8"},
		{"superj": "0x0435b75757dc36dd78125d7cfbb736a8a51ddd86", "abc123": "0x0000000000000000000000000000000000000001"},
	}
	for _, m := range ok {
		c := &NodeConfig{RPC: RPCSettings{DIDRegistries: m}}
		if err := c.ValidateDIDRegistries(); err != nil {
			t.Fatalf("%v: %v", m, err)
		}
	}
	bad := map[string]map[string]string{
		"upper-case issuer": {"SuperJ": "0xfB8496d86F2bD5B950dBf3134C39c3B70F8877F8"},
		"issuer with dash":  {"super-j": "0xfB8496d86F2bD5B950dBf3134C39c3B70F8877F8"},
		"empty issuer":      {"": "0xfB8496d86F2bD5B950dBf3134C39c3B70F8877F8"},
		"metamask":          {"metamask": "0xfB8496d86F2bD5B950dBf3134C39c3B70F8877F8"},
		"short address":     {"superj": "0x1234"},
		"no 0x":             {"superj": "fB8496d86F2bD5B950dBf3134C39c3B70F8877F8"},
		"empty address":     {"superj": ""},
		"zero address":      {"superj": "0x0000000000000000000000000000000000000000"},
	}
	for name, m := range bad {
		c := &NodeConfig{RPC: RPCSettings{DIDRegistries: m}}
		if err := c.ValidateDIDRegistries(); err == nil {
			t.Fatalf("%s: accepted %v", name, m)
		}
	}
}

func TestDefaultConfigHasNoDIDRegistries(t *testing.T) {
	if n := len(DefaultConfig().RPC.DIDRegistries); n != 0 {
		t.Fatalf("compiled default has %d registries, want none", n)
	}
}

func TestDIDRegistriesEnv(t *testing.T) {
	t.Setenv(didRegistriesEnv, " SuperJ=0xfB8496d86F2bD5B950dBf3134C39c3B70F8877F8 , other=0x0000000000000000000000000000000000000002,")
	c := &NodeConfig{RPC: RPCSettings{DIDRegistries: map[string]string{"old": "0x0000000000000000000000000000000000000003"}}}
	if err := applyDIDRegistriesEnv(c); err != nil {
		t.Fatal(err)
	}
	if len(c.RPC.DIDRegistries) != 2 || c.RPC.DIDRegistries["superj"] != "0xfB8496d86F2bD5B950dBf3134C39c3B70F8877F8" {
		t.Fatalf("got %v", c.RPC.DIDRegistries)
	}
	t.Setenv(didRegistriesEnv, "")
	if err := applyDIDRegistriesEnv(c); err != nil || len(c.RPC.DIDRegistries) != 0 {
		t.Fatalf("empty env: %v, %v", c.RPC.DIDRegistries, err)
	}
	for _, bad := range []string{"superj", "superj=0x1,superj=0x2"} {
		t.Setenv(didRegistriesEnv, bad)
		if err := applyDIDRegistriesEnv(c); err == nil || !strings.Contains(err.Error(), didRegistriesEnv) {
			t.Fatalf("%q: err %v", bad, err)
		}
	}
}

// Each shipped yaml lists the SuperJ registry of its own chain, and validates.
func TestShippedYAMLDIDRegistries(t *testing.T) {
	want := map[string]struct {
		chainID int
		addr    string
	}{
		"jmdn_default.yaml":  {7000700, "0xfB8496d86F2bD5B950dBf3134C39c3B70F8877F8"},
		"jmdn_exchange.yaml": {7000700, "0xfB8496d86F2bD5B950dBf3134C39c3B70F8877F8"},
		"jmdn_testnet.yaml":  {8000800, "0x0435b75757dC36DD78125d7cFBB736a8A51ddd86"},
	}
	for name, w := range want {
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
		if cfg.Network.ChainID != w.chainID {
			t.Fatalf("%s: chain_id %d, want %d", name, cfg.Network.ChainID, w.chainID)
		}
		if got := cfg.RPC.DIDRegistries; len(got) != 1 || got["superj"] != w.addr {
			t.Fatalf("%s: did_registries %v, want superj=%s", name, got, w.addr)
		}
		if err := cfg.ValidateDIDRegistries(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
}
