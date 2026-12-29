package settings

import (
	"os"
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
	t.Setenv(didRegistriesEnv, "") // restored after the test
	if err := os.Unsetenv(didRegistriesEnv); err != nil {
		t.Fatal(err)
	}
	if _, set, err := didRegistriesFromEnv(); set || err != nil {
		t.Fatalf("unset variable: set=%v err=%v", set, err)
	}
	t.Setenv(didRegistriesEnv, " SuperJ=0xfB8496d86F2bD5B950dBf3134C39c3B70F8877F8 , other=0x0000000000000000000000000000000000000002,")
	m, set, err := didRegistriesFromEnv()
	if err != nil || !set {
		t.Fatalf("set=%v err=%v", set, err)
	}
	if len(m) != 2 || m["superj"] != "0xfB8496d86F2bD5B950dBf3134C39c3B70F8877F8" {
		t.Fatalf("got %v", m)
	}
	t.Setenv(didRegistriesEnv, "")
	if m, set, err := didRegistriesFromEnv(); err != nil || !set || len(m) != 0 {
		t.Fatalf("empty env: %v, set=%v, %v", m, set, err)
	}
	for _, bad := range []string{"superj", "superj=0x1,superj=0x2"} {
		t.Setenv(didRegistriesEnv, bad)
		if _, _, err := didRegistriesFromEnv(); err == nil || !strings.Contains(err.Error(), didRegistriesEnv) {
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

// JMDN_RPC_DID_REGISTRIES replaces rpc.did_registries through Load whatever the
// file holds under the key: entries, an empty map, nothing, or no key at all.
// An empty key (did_registries: with no entries) used to stop Load with an
// unmarshal error that did not name the variable.
func TestDIDRegistriesEnv_Load(t *testing.T) {
	const superj = "0xfB8496d86F2bD5B950dBf3134C39c3B70F8877F8"
	const other = "0x0000000000000000000000000000000000000002"
	files := map[string]string{
		"empty key":   "rpc:\n  did_registries:\n",
		"empty map":   "rpc:\n  did_registries: {}\n",
		"entries":     "rpc:\n  did_registries:\n    old: \"0x0000000000000000000000000000000000000003\"\n    superj: \"0x0000000000000000000000000000000000000004\"\n",
		"no key":      "rpc:\n  batch:\n    max_size: 10\n",
		"no rpc keys": "node:\n  alias: test\n",
	}
	for name, body := range files {
		t.Run(name, func(t *testing.T) {
			t.Setenv(didRegistriesEnv, "SuperJ="+superj+",other="+other)
			got := loadFromTempConfig(t, body).RPC.DIDRegistries
			if len(got) != 2 || got["superj"] != superj || got["other"] != other {
				t.Fatalf("did_registries %v, want superj=%s other=%s", got, superj, other)
			}
		})
		t.Run(name+", empty variable", func(t *testing.T) {
			t.Setenv(didRegistriesEnv, "")
			if got := loadFromTempConfig(t, body).RPC.DIDRegistries; len(got) != 0 {
				t.Fatalf("did_registries %v, want none", got)
			}
		})
		t.Run(name+", malformed variable", func(t *testing.T) {
			t.Setenv(didRegistriesEnv, "superj")
			if err := loadErrFromTempConfig(t, body); err == nil || !strings.Contains(err.Error(), didRegistriesEnv) {
				t.Fatalf("want an error naming %s, got %v", didRegistriesEnv, err)
			}
		})
	}
	// Without the variable, the file's entries load as written.
	t.Setenv(didRegistriesEnv, "") // restored after the test
	if err := os.Unsetenv(didRegistriesEnv); err != nil {
		t.Fatal(err)
	}
	got := loadFromTempConfig(t, files["entries"]).RPC.DIDRegistries
	if len(got) != 2 || got["old"] != "0x0000000000000000000000000000000000000003" {
		t.Fatalf("did_registries from the file: %v", got)
	}
}

// A registry address the file quotes with surrounding spaces is used trimmed,
// so the value the start-up check accepts is the value the lookup uses. The
// check itself validates the value as given: a padded value that did not come
// through Load is refused, not passed and then skipped by every lookup.
func TestDIDRegistries_PaddedAddress(t *testing.T) {
	const superj = "0xfB8496d86F2bD5B950dBf3134C39c3B70F8877F8"
	t.Setenv(didRegistriesEnv, "") // restored after the test
	if err := os.Unsetenv(didRegistriesEnv); err != nil {
		t.Fatal(err)
	}
	cfg := loadFromTempConfig(t, "rpc:\n  did_registries:\n    superj: \" "+superj+"\t\"\n")
	if got := cfg.RPC.DIDRegistries["superj"]; got != superj {
		t.Fatalf("loaded address %q, want %q", got, superj)
	}
	if err := cfg.ValidateDIDRegistries(); err != nil {
		t.Fatalf("loaded padded address: %v", err)
	}
	c := &NodeConfig{RPC: RPCSettings{DIDRegistries: map[string]string{"superj": " " + superj + " "}}}
	if err := c.ValidateDIDRegistries(); err == nil {
		t.Fatal("a padded address that did not come through Load was accepted")
	}
}

// A well-formed JMDN_RPC_DID_REGISTRIES entry that is not a valid registry is
// refused at start with an error naming the variable, not the yaml key the
// operator never set. The same entry from the file still names the key.
func TestDIDRegistries_InvalidEntryNamesItsSource(t *testing.T) {
	bad := map[string]string{
		"short address": "superj=0x1234",
		"empty issuer":  "=0xfB8496d86F2bD5B950dBf3134C39c3B70F8877F8",
		"zero address":  "superj=0x0000000000000000000000000000000000000000",
		"metamask":      "metamask=0xfB8496d86F2bD5B950dBf3134C39c3B70F8877F8",
		"issuer dash":   "super-j=0xfB8496d86F2bD5B950dBf3134C39c3B70F8877F8",
	}
	for name, v := range bad {
		t.Run("env "+name, func(t *testing.T) {
			t.Setenv(didRegistriesEnv, v)
			err := loadFromTempConfig(t, "rpc:\n  did_registries:\n    other: \"0x0000000000000000000000000000000000000002\"\n").ValidateDIDRegistries()
			if err == nil || !strings.Contains(err.Error(), didRegistriesEnv) {
				t.Fatalf("%q: want an error naming %s, got %v", v, didRegistriesEnv, err)
			}
		})
	}
	t.Run("file short address", func(t *testing.T) {
		t.Setenv(didRegistriesEnv, "") // restored after the test
		if err := os.Unsetenv(didRegistriesEnv); err != nil {
			t.Fatal(err)
		}
		err := loadFromTempConfig(t, "rpc:\n  did_registries:\n    superj: \"0x1234\"\n").ValidateDIDRegistries()
		if err == nil || !strings.Contains(err.Error(), "rpc.did_registries.superj") || strings.Contains(err.Error(), didRegistriesEnv) {
			t.Fatalf("want an error naming rpc.did_registries.superj only, got %v", err)
		}
	})
}

// A registry entry written with no value (superj: with nothing after it) is
// dropped by viper's Unmarshal. It must still reach the start-up check and be
// refused there, naming rpc.did_registries.<issuer>, instead of starting with
// that registry silently off. An empty did_registries: key is still no
// registries, and the variable still replaces the file's entries.
func TestDIDRegistries_EntryWithNoValue(t *testing.T) {
	const superj = "0xfB8496d86F2bD5B950dBf3134C39c3B70F8877F8"
	t.Setenv(didRegistriesEnv, "") // restored after the test
	if err := os.Unsetenv(didRegistriesEnv); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"alone":       "rpc:\n  did_registries:\n    superj:\n",
		"tilde":       "rpc:\n  did_registries:\n    superj: ~\n",
		"beside good": "rpc:\n  did_registries:\n    other: \"" + superj + "\"\n    superj:\n",
	} {
		t.Run(name, func(t *testing.T) {
			err := loadFromTempConfig(t, body).ValidateDIDRegistries()
			if err == nil || !strings.Contains(err.Error(), "rpc.did_registries.superj") {
				t.Fatalf("want a refusal naming rpc.did_registries.superj, got %v", err)
			}
		})
	}
	t.Run("empty key", func(t *testing.T) {
		cfg := loadFromTempConfig(t, "rpc:\n  did_registries:\n")
		if len(cfg.RPC.DIDRegistries) != 0 || cfg.ValidateDIDRegistries() != nil {
			t.Fatalf("empty did_registries: got %v", cfg.RPC.DIDRegistries)
		}
	})
	t.Run("variable set", func(t *testing.T) {
		t.Setenv(didRegistriesEnv, "superj="+superj)
		cfg := loadFromTempConfig(t, "rpc:\n  did_registries:\n    other:\n")
		if got := cfg.RPC.DIDRegistries; len(got) != 1 || got["superj"] != superj {
			t.Fatalf("did_registries %v, want only superj from the variable", got)
		}
		if err := cfg.ValidateDIDRegistries(); err != nil {
			t.Fatalf("variable set: %v", err)
		}
	})
}
