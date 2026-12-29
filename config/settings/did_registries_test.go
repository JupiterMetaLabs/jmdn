package settings

import (
	"os"
	"path/filepath"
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

// Every spelling of rpc.did_registries viper reads, crossed with the
// variable unset and set. With the variable unset, an issuer whose value is
// not an address (no value, null, an empty string, a map, a list, or a scalar
// that is not a string) must stop the node naming rpc.did_registries.superj,
// whatever spelling it is written in; a valid address loads in every
// spelling. With the variable set, its map replaces the file's whatever the
// file holds. The outcome is Load's error, or else the start-up check's.
func TestDIDRegistries_EveryForm(t *testing.T) {
	const superj = "0xfB8496d86F2bD5B950dBf3134C39c3B70F8877F8"
	const other = "0x0000000000000000000000000000000000000002"
	const envMap = "superj=" + superj
	type want int
	const (
		refused want = iota // error naming rpc.did_registries.superj
		loads               // loads, validates; map below
	)
	forms := []struct {
		name, body string
		unset      want
		unsetMap   map[string]string // for loads
	}{
		{"nested no value", "rpc:\n  did_registries:\n    superj:\n", refused, nil},
		{"nested ~", "rpc:\n  did_registries:\n    superj: ~\n", refused, nil},
		{"nested null", "rpc:\n  did_registries:\n    superj: null\n", refused, nil},
		{"nested empty string", "rpc:\n  did_registries:\n    superj: \"\"\n", refused, nil},
		{"nested spaces", "rpc:\n  did_registries:\n    superj: \"  \"\n", refused, nil},
		{"nested empty map", "rpc:\n  did_registries:\n    superj: {}\n", refused, nil},
		{"nested map of null", "rpc:\n  did_registries:\n    superj: {a: ~}\n", refused, nil},
		{"nested map", "rpc:\n  did_registries:\n    superj: {a: x}\n", refused, nil},
		{"nested empty list", "rpc:\n  did_registries:\n    superj: []\n", refused, nil},
		{"nested list", "rpc:\n  did_registries:\n    superj: [\"" + superj + "\"]\n", refused, nil},
		{"nested int", "rpc:\n  did_registries:\n    superj: 123\n", refused, nil},
		{"nested bool", "rpc:\n  did_registries:\n    superj: true\n", refused, nil},
		{"nested unquoted short hex", "rpc:\n  did_registries:\n    superj: 0x0000000000000000000000000000000000000003\n", refused, nil},
		{"nested no value beside good", "rpc:\n  did_registries:\n    other: \"" + other + "\"\n    superj:\n", refused, nil},
		{"upper-case no value", "rpc:\n  did_registries:\n    SuperJ:\n", refused, nil},
		{"dotted root no value", "rpc.did_registries.superj:\n", refused, nil},
		{"dotted root no value beside rpc keys", "rpc:\n  batch:\n    max_size: 10\nrpc.did_registries.superj:\n", refused, nil},
		{"dotted root empty map", "rpc.did_registries.superj: {}\n", refused, nil},
		{"dotted root deeper no value", "rpc.did_registries.superj.a:\n", refused, nil},
		{"dotted root map no value", "rpc.did_registries:\n  superj:\n", refused, nil},
		{"dotted under rpc no value", "rpc:\n  did_registries.superj:\n", refused, nil},
		{"dotted under rpc empty map", "rpc:\n  did_registries.superj: {}\n", refused, nil},
		{"upper-case dotted root no value", "RPC.Did_Registries.SuperJ:\n", refused, nil},
		{"nested valid", "rpc:\n  did_registries:\n    superj: \"" + superj + "\"\n", loads, map[string]string{"superj": superj}},
		{"upper-case valid", "rpc:\n  did_registries:\n    SuperJ: \"" + superj + "\"\n", loads, map[string]string{"superj": superj}},
		{"dotted root valid", "rpc.did_registries.superj: \"" + superj + "\"\n", loads, map[string]string{"superj": superj}},
		{"dotted under rpc valid", "rpc:\n  did_registries.superj: \"" + superj + "\"\n", loads, map[string]string{"superj": superj}},
		{"empty key", "rpc:\n  did_registries:\n", loads, map[string]string{}},
		{"null key", "rpc:\n  did_registries: ~\n", loads, map[string]string{}},
		{"empty map key", "rpc:\n  did_registries: {}\n", loads, map[string]string{}},
		{"no key", "rpc:\n  batch:\n    max_size: 10\n", loads, map[string]string{}},
	}
	sameMap := func(got, want map[string]string) bool {
		if len(got) != len(want) {
			return false
		}
		for k, v := range want {
			if got[k] != v {
				return false
			}
		}
		return true
	}
	outcome := func(t *testing.T, body string) (*NodeConfig, error) {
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
		cfg, err := Load()
		if err != nil {
			return nil, err
		}
		return cfg, cfg.ValidateDIDRegistries()
	}
	for _, f := range forms {
		t.Run("unset/"+f.name, func(t *testing.T) {
			t.Setenv(didRegistriesEnv, "") // restored after the test
			if err := os.Unsetenv(didRegistriesEnv); err != nil {
				t.Fatal(err)
			}
			cfg, err := outcome(t, f.body)
			switch f.unset {
			case refused:
				if err == nil || !strings.Contains(err.Error(), "rpc.did_registries.superj") {
					got := map[string]string(nil)
					if cfg != nil {
						got = cfg.RPC.DIDRegistries
					}
					t.Fatalf("want a refusal naming rpc.did_registries.superj, got err=%v map=%v", err, got)
				}
			case loads:
				if err != nil || !sameMap(cfg.RPC.DIDRegistries, f.unsetMap) {
					t.Fatalf("want %v loaded and valid, got err=%v", f.unsetMap, err)
				}
			}
		})
		t.Run("set/"+f.name, func(t *testing.T) {
			t.Setenv(didRegistriesEnv, envMap)
			cfg, err := outcome(t, f.body)
			if err != nil || !sameMap(cfg.RPC.DIDRegistries, map[string]string{"superj": superj}) {
				t.Fatalf("want the variable's map, got err=%v", err)
			}
		})
	}
	// The undocumented per-key variable viper's AutomaticEnv honours for a key
	// the file names: an issuer it supplies is loaded, never overwritten.
	t.Run("unset/per-key variable over no value", func(t *testing.T) {
		t.Setenv(didRegistriesEnv, "") // restored after the test
		if err := os.Unsetenv(didRegistriesEnv); err != nil {
			t.Fatal(err)
		}
		t.Setenv(didRegistriesEnv+"_SUPERJ", superj)
		cfg, err := outcome(t, "rpc:\n  did_registries:\n    superj:\n")
		if err != nil || !sameMap(cfg.RPC.DIDRegistries, map[string]string{"superj": superj}) {
			t.Fatalf("want superj from the per-key variable, got err=%v", err)
		}
	})
}
