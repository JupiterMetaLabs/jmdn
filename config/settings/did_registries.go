package settings

import (
	"fmt"
	"maps"
	"os"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/spf13/viper"
	"go.yaml.in/yaml/v3"
)

// didIssuerRe is an issuer name usable in rpc.did_registries: the <issuer>
// segment of did:jmdt:<issuer>:<address>, lower-case letters and digits.
var didIssuerRe = regexp.MustCompile(`^[a-z0-9]+$`)

// didRegistriesEnv overrides rpc.did_registries when set: comma-separated
// issuer=address pairs. An empty value means no registries.
const didRegistriesEnv = "JMDN_RPC_DID_REGISTRIES"

// zeroHexAddress is the 20-byte zero address in 0x form.
const zeroHexAddress = "0x0000000000000000000000000000000000000000"

// didRegistriesKey is the settings key of the registry map.
const didRegistriesKey = "rpc.did_registries"

// didRegistryIssuersInFile returns every issuer the config file names under
// rpc.did_registries, in any spelling viper reads: nested maps, a dotted key
// at the root (rpc.did_registries.superj) or under rpc
// (did_registries.superj), any letter case (viper folds keys to lower case),
// and whatever the value is (no value, null, a scalar, a map, a list). It
// reads the file itself, with the YAML library viper uses, because viper
// keeps no trace of some of these: Unmarshal skips a null value, and a dotted
// key whose value is an empty map is in no key list.
func didRegistryIssuersInFile(v *viper.Viper) (map[string]bool, error) {
	issuers := map[string]bool{}
	if v.ConfigFileUsed() == "" {
		return issuers, nil
	}
	b, err := os.ReadFile(v.ConfigFileUsed())
	if err != nil {
		return nil, err
	}
	var root map[string]any
	if err := yaml.Unmarshal(b, &root); err != nil {
		return nil, err
	}
	target := strings.Split(didRegistriesKey, ".")
	var walk func(node map[string]any, path []string)
	walk = func(node map[string]any, path []string) {
		for k, val := range node {
			p := append(path[:len(path):len(path)], strings.Split(strings.ToLower(k), ".")...)
			if len(p) > len(target) {
				if slices.Equal(p[:len(target)], target) {
					issuers[p[len(target)]] = true
				}
				continue
			}
			if !slices.Equal(p, target[:len(p)]) {
				continue
			}
			if m := yamlMap(val); m != nil {
				walk(m, p)
			}
		}
	}
	walk(root, nil)
	return issuers, nil
}

// yamlMap returns a decoded YAML mapping with string keys, or nil.
func yamlMap(val any) map[string]any {
	switch m := val.(type) {
	case map[string]any:
		return m
	case map[any]any:
		out := make(map[string]any, len(m))
		for k, v := range m {
			out[fmt.Sprint(k)] = v
		}
		return out
	}
	return nil
}

// refuseDIDRegistryValuesNotLoadable runs before Unmarshal, for a map read
// from the file. An issuer whose value, as viper resolves it, is a map or a
// list is refused here, naming rpc.did_registries.<issuer>; Unmarshal would
// either drop it (an empty map, or a map of nulls) or stop with an error that
// does not name the key.
func refuseDIDRegistryValuesNotLoadable(v *viper.Viper, issuers map[string]bool) error {
	for _, issuer := range slices.Sorted(maps.Keys(issuers)) {
		val := v.Get(didRegistriesKey + "." + issuer)
		if val == nil {
			continue
		}
		switch reflect.ValueOf(val).Kind() {
		case reflect.Map:
			return fmt.Errorf("%s.%s: not an address (a map)", didRegistriesKey, issuer)
		case reflect.Slice, reflect.Array:
			return fmt.Errorf("%s.%s: not an address (a list)", didRegistriesKey, issuer)
		}
	}
	return nil
}

// refuseDIDRegistriesNotLoaded runs after Unmarshal, for a map read from the
// file. An issuer the file names that Unmarshal did not load (it was written
// with no value or null) is refused, naming rpc.did_registries.<issuer>, so
// the node never starts with that registry silently off. An issuer Unmarshal
// loaded, by whatever path, is left as loaded for ValidateDIDRegistries.
func refuseDIDRegistriesNotLoaded(cfg *NodeConfig, issuers map[string]bool) error {
	for _, issuer := range slices.Sorted(maps.Keys(issuers)) {
		if _, ok := cfg.RPC.DIDRegistries[issuer]; !ok {
			return fmt.Errorf("%s.%s: no address given", didRegistriesKey, issuer)
		}
	}
	return nil
}

// normalizeDIDRegistries trims the spaces around each registry address, as
// the variable's parser does, so that a quoted, padded address in the file is
// the one ValidateDIDRegistries checks and the lookup uses.
func normalizeDIDRegistries(cfg *NodeConfig) {
	for issuer, addr := range cfg.RPC.DIDRegistries {
		cfg.RPC.DIDRegistries[issuer] = strings.TrimSpace(addr)
	}
}

// ValidateDIDRegistries checks rpc.did_registries. Each issuer must match
// [a-z0-9]+ and must not be metamask (block apply writes did:jmdt:metamask for
// every new account, so the account row is its only source); each address must
// be a non-zero 20-byte hex address. A bad entry stops the node rather than
// being skipped, so a typo cannot silently turn the lookup off. Each address
// is checked exactly as the lookup will use it (Load has trimmed it). Errors
// name where the map came from: JMDN_RPC_DID_REGISTRIES when Load took it from
// the variable, rpc.did_registries otherwise.
func (c *NodeConfig) ValidateDIDRegistries() error {
	source := "rpc.did_registries"
	entry := func(issuer string) string { return source + "." + issuer }
	if c.RPC.didRegistriesFromEnv {
		source = didRegistriesEnv
		entry = func(issuer string) string { return source + ": " + issuer }
	}
	issuers := make([]string, 0, len(c.RPC.DIDRegistries))
	for issuer := range c.RPC.DIDRegistries {
		issuers = append(issuers, issuer)
	}
	sort.Strings(issuers)
	for _, issuer := range issuers {
		addr := c.RPC.DIDRegistries[issuer]
		if !didIssuerRe.MatchString(issuer) {
			return fmt.Errorf("%s: issuer %q must be lower-case letters and digits ([a-z0-9]+)", source, issuer)
		}
		if issuer == "metamask" {
			return fmt.Errorf("%s: issuer %q cannot have a registry: block apply writes its DIDs to the account row, which is its only source", source, issuer)
		}
		if !hexAddressRe.MatchString(addr) {
			return fmt.Errorf("%s: %q is not a 20-byte hex address (0x + 40 hex digits)", entry(issuer), addr)
		}
		if strings.EqualFold(addr, zeroHexAddress) {
			return fmt.Errorf("%s: the zero address is not a registry", entry(issuer))
		}
	}
	return nil
}

// didRegistriesFromEnv parses JMDN_RPC_DID_REGISTRIES; set is false when the
// variable is not set. viper cannot bind a map to one environment variable, so
// the list is parsed here. Issuer names are lower-cased, as viper lower-cases
// YAML map keys.
func didRegistriesFromEnv() (m map[string]string, set bool, err error) {
	raw, ok := os.LookupEnv(didRegistriesEnv)
	if !ok {
		return nil, false, nil
	}
	m = map[string]string{}
	for _, pair := range strings.Split(raw, ",") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		issuer, addr, found := strings.Cut(pair, "=")
		if !found {
			return nil, true, fmt.Errorf("%s: %q is not issuer=address", didRegistriesEnv, pair)
		}
		issuer = strings.ToLower(strings.TrimSpace(issuer))
		if _, dup := m[issuer]; dup {
			return nil, true, fmt.Errorf("%s: issuer %q is listed twice", didRegistriesEnv, issuer)
		}
		m[issuer] = strings.TrimSpace(addr)
	}
	return m, true, nil
}
