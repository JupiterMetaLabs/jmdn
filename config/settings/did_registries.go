package settings

import (
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"

	"github.com/spf13/viper"
)

// didIssuerRe is an issuer name usable in rpc.did_registries: the <issuer>
// segment of did:jmdt:<issuer>:<address>, lower-case letters and digits.
var didIssuerRe = regexp.MustCompile(`^[a-z0-9]+$`)

// didRegistriesEnv overrides rpc.did_registries when set: comma-separated
// issuer=address pairs. An empty value means no registries.
const didRegistriesEnv = "JMDN_RPC_DID_REGISTRIES"

// zeroHexAddress is the 20-byte zero address in 0x form.
const zeroHexAddress = "0x0000000000000000000000000000000000000000"

// keepDIDRegistryEntriesWithNoValue puts back, with an empty address, every
// rpc.did_registries entry the file writes with no value (issuer: and nothing
// after it). viper's Unmarshal drops keys whose value is null, so without this
// such an entry would never reach ValidateDIDRegistries and the node would
// start with that registry silently off; with it the entry is refused there
// like an empty address. Only for a map read from the file: the variable
// replaces the file's entries.
func keepDIDRegistryEntriesWithNoValue(v *viper.Viper, cfg *NodeConfig) {
	raw, ok := v.Get("rpc.did_registries").(map[string]any)
	if !ok {
		return
	}
	for issuer, val := range raw {
		if val != nil {
			continue
		}
		if cfg.RPC.DIDRegistries == nil {
			cfg.RPC.DIDRegistries = map[string]string{}
		}
		cfg.RPC.DIDRegistries[issuer] = ""
	}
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
