package settings

import (
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
)

// didIssuerRe is an issuer name usable in rpc.did_registries: the <issuer>
// segment of did:jmdt:<issuer>:<address>, lower-case letters and digits.
var didIssuerRe = regexp.MustCompile(`^[a-z0-9]+$`)

// didRegistriesEnv overrides rpc.did_registries when set: comma-separated
// issuer=address pairs. An empty value means no registries.
const didRegistriesEnv = "JMDN_RPC_DID_REGISTRIES"

// zeroHexAddress is the 20-byte zero address in 0x form.
const zeroHexAddress = "0x0000000000000000000000000000000000000000"

// ValidateDIDRegistries checks rpc.did_registries. Each issuer must match
// [a-z0-9]+ and must not be metamask (block apply writes did:jmdt:metamask for
// every new account, so the account row is its only source); each address must
// be a non-zero 20-byte hex address. A bad entry stops the node rather than
// being skipped, so a typo cannot silently turn the lookup off.
func (c *NodeConfig) ValidateDIDRegistries() error {
	issuers := make([]string, 0, len(c.RPC.DIDRegistries))
	for issuer := range c.RPC.DIDRegistries {
		issuers = append(issuers, issuer)
	}
	sort.Strings(issuers)
	for _, issuer := range issuers {
		addr := strings.TrimSpace(c.RPC.DIDRegistries[issuer])
		if !didIssuerRe.MatchString(issuer) {
			return fmt.Errorf("rpc.did_registries: issuer %q must be lower-case letters and digits ([a-z0-9]+)", issuer)
		}
		if issuer == "metamask" {
			return fmt.Errorf("rpc.did_registries: issuer %q cannot have a registry: block apply writes its DIDs to the account row, which is its only source", issuer)
		}
		if !hexAddressRe.MatchString(addr) {
			return fmt.Errorf("rpc.did_registries.%s: %q is not a 20-byte hex address (0x + 40 hex digits)", issuer, addr)
		}
		if strings.EqualFold(addr, zeroHexAddress) {
			return fmt.Errorf("rpc.did_registries.%s: the zero address is not a registry", issuer)
		}
	}
	return nil
}

// applyDIDRegistriesEnv replaces cfg.RPC.DIDRegistries with
// JMDN_RPC_DID_REGISTRIES when that variable is set. viper cannot bind a map to
// one environment variable, so the list is parsed here. Issuer names are
// lower-cased, as viper lower-cases YAML map keys.
func applyDIDRegistriesEnv(cfg *NodeConfig) error {
	raw, ok := os.LookupEnv(didRegistriesEnv)
	if !ok {
		return nil
	}
	m := map[string]string{}
	for _, pair := range strings.Split(raw, ",") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		issuer, addr, found := strings.Cut(pair, "=")
		if !found {
			return fmt.Errorf("%s: %q is not issuer=address", didRegistriesEnv, pair)
		}
		issuer = strings.ToLower(strings.TrimSpace(issuer))
		if _, dup := m[issuer]; dup {
			return fmt.Errorf("%s: issuer %q is listed twice", didRegistriesEnv, issuer)
		}
		m[issuer] = strings.TrimSpace(addr)
	}
	cfg.RPC.DIDRegistries = m
	return nil
}
