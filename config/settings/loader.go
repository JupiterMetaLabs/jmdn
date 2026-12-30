package settings

import (
	"fmt"
	"os"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/viper"
	"go.yaml.in/yaml/v3"
)

// globalCfg holds the loaded configuration for package-level access.
var globalCfg *NodeConfig

// loadWarnings holds the warnings of the last successful Load; see LoadWarnings.
var loadWarnings []string

// Load reads configuration from file, environment, and returns a populated NodeConfig.
// It also stores the config for package-level access via Get().
// Call this once at startup, after CLI flags are parsed.
//
// Config file search paths: ./jmdn.yaml, /etc/jmdn/jmdn.yaml
// Environment prefix: JMDN_ (e.g. JMDN_NODE_CHAIN_ID, JMDN_LOGGING_OTEL_ENDPOINT)
func Load() (*NodeConfig, error) {
	loadWarnings = nil
	v := viper.New()

	// 1. Set defaults from our DefaultConfig
	setDefaults(v)

	// 4. Config file paths (First found wins)
	// Priority 1: /etc/jmdn/ (System)
	// Priority 2: ./ (Local)
	v.SetConfigName("jmdn")
	v.SetConfigType("yaml")
	v.AddConfigPath("/etc/jmdn/")
	v.AddConfigPath(".")

	// 5. Read config file (optional — not an error if missing)
	if err := v.ReadInConfig(); err != nil {
		if _, ok := err.(viper.ConfigFileNotFoundError); !ok {
			return nil, fmt.Errorf("reading config file: %w", err)
		}
		fmt.Println("No configuration file found, using defaults and environment variables")
	} else {
		fmt.Printf("Configuration loaded from: %s\n", v.ConfigFileUsed())
	}

	// 6. Environment variables (Highest priority after flags)
	v.SetEnvPrefix("JMDN")
	v.SetEnvKeyReplacer(strings.NewReplacer(".", "_", "-", "_"))
	v.AutomaticEnv()
	// Explicitly support non-prefixed Thebe env vars.
	if err := v.BindEnv("thebe.sql_dsn", "THEBE_SQL_DSN"); err != nil {
		return nil, fmt.Errorf("binding THEBE_SQL_DSN: %w", err)
	}
	if err := v.BindEnv("thebe.redis_url", "THEBE_REDIS_URL"); err != nil {
		return nil, fmt.Errorf("binding THEBE_REDIS_URL: %w", err)
	}
	if err := v.BindEnv("thebe.stream_name", "THEBE_STREAM_NAME"); err != nil {
		return nil, fmt.Errorf("binding THEBE_STREAM_NAME: %w", err)
	}
	if err := v.BindEnv("thebe.max_len", "THEBE_MAX_LEN"); err != nil {
		return nil, fmt.Errorf("binding THEBE_MAX_LEN: %w", err)
	}
	if err := v.BindEnv("thebe.group_name", "THEBE_GROUP_NAME"); err != nil {
		return nil, fmt.Errorf("binding THEBE_GROUP_NAME: %w", err)
	}

	// Bind the selection secrets to their explicit, documented env var names
	// (these differ from the auto-derived JMDN_SELECTION_* names, so bind them
	// directly). BindEnv with explicit names bypasses the prefix.
	_ = v.BindEnv("selection.mnemonic", "JMDN_NODE_SELECTION_MNEMONIC")
	_ = v.BindEnv("selection.salt", "JMDN_NETWORK_SALT")
	// AutomaticEnv does not reach these through Unmarshal — bind explicitly so
	// JMDN_SECURITY_ENABLED=false actually disables the gatekeeper (TLS/auth). Without
	// this, services stay TLS even when the env/partial-yaml says disabled.
	_ = v.BindEnv("security.enabled", "JMDN_SECURITY_ENABLED")

	// AutomaticEnv does not reach nested keys through Unmarshal, so every
	// tx_status key is bound explicitly — otherwise JMDN_TX_STATUS_ENABLED=true
	// would silently do nothing and the feature would appear broken rather than
	// off. Same reason as the security.enabled bind above.
	for key, env := range map[string]string{
		"tx_status.enabled":                   "JMDN_TX_STATUS_ENABLED",
		"tx_status.submit_record_ttl":         "JMDN_TX_STATUS_SUBMIT_RECORD_TTL",
		"tx_status.submit_record_capacity":    "JMDN_TX_STATUS_SUBMIT_RECORD_CAPACITY",
		"tx_status.mempool_timeout":           "JMDN_TX_STATUS_MEMPOOL_TIMEOUT",
		"tx_status.chain_timeout":             "JMDN_TX_STATUS_CHAIN_TIMEOUT",
		"tx_status.negative_cache_ttl":        "JMDN_TX_STATUS_NEGATIVE_CACHE_TTL",
		"tx_status.negative_cache_size":       "JMDN_TX_STATUS_NEGATIVE_CACHE_SIZE",
		"tx_status.rate_limit_per_sec":        "JMDN_TX_STATUS_RATE_LIMIT_PER_SEC",
		"tx_status.rate_limit_burst":          "JMDN_TX_STATUS_RATE_LIMIT_BURST",
		"tx_status.breaker_failure_threshold": "JMDN_TX_STATUS_BREAKER_FAILURE_THRESHOLD",
		"tx_status.breaker_cooldown":          "JMDN_TX_STATUS_BREAKER_COOLDOWN",
		"tx_status.pending_tx_by_hash":        "JMDN_TX_STATUS_PENDING_TX_BY_HASH",

		// Public JSON-RPC cost bounds. Bound explicitly for the same reason as
		// tx_status above: AutomaticEnv does not reach nested keys through
		// Unmarshal, so JMDN_RPC_LOGS_MAX_BLOCK_SPAN would be silently ignored.
		"rpc.logs.max_block_span":   "JMDN_RPC_LOGS_MAX_BLOCK_SPAN",
		"rpc.logs.max_results":      "JMDN_RPC_LOGS_MAX_RESULTS",
		"rpc.logs.max_scan_blocks":  "JMDN_RPC_LOGS_MAX_SCAN_BLOCKS",
		"rpc.logs.max_addresses":    "JMDN_RPC_LOGS_MAX_ADDRESSES",
		"rpc.batch.max_size":        "JMDN_RPC_BATCH_MAX_SIZE",
		"rpc.batch.max_concurrency": "JMDN_RPC_BATCH_MAX_CONCURRENCY",
		// Chain-head checkpoint feature. Bound explicitly for the
		// same reason as tx_status/security: AutomaticEnv does not reach nested
		// keys through Unmarshal, so JMDN_CHECKPOINT_ENABLED=true would silently
		// do nothing otherwise.
		"checkpoint.enabled":          "JMDN_CHECKPOINT_ENABLED",
		"checkpoint.boot_fail_closed": "JMDN_CHECKPOINT_BOOT_FAIL_CLOSED",
		"checkpoint.cadence_blocks":   "JMDN_CHECKPOINT_CADENCE_BLOCKS",
		// Buddy staking rewards (off until reward_split_from_height). Same
		// nested-key reason.
		"consensus.reward_address":           "JMDN_CONSENSUS_REWARD_ADDRESS",
		"consensus.reward_split_from_height": "JMDN_CONSENSUS_REWARD_SPLIT_FROM_HEIGHT",
		// Authenticated committee snapshot source. Required by the SEQUENCER to
		// wire the committee sources (Sequencer/consensus_statemachine.go gates
		// eligibility and reward-address wiring on seed_authority_bls_pub != "" &&
		// seednode != ""); the pinned key also verifies the chain-anchored
		// snapshots the reward split reads from reward_split_from_height. Same
		// nested-key reason as above — AutomaticEnv does not reach nested keys
		// through Unmarshal.
		"consensus.seed_authority_bls_pub": "JMDN_CONSENSUS_SEED_AUTHORITY_BLS_PUB",
		"network.seednode":                 "JMDN_NETWORK_SEEDNODE",
		// The epoch-clock divisor MUST equal the seed's (unix/seconds). A mismatch
		// makes jmdn compute a different "current epoch" than the seed signed the
		// snapshot under, so the ±1 freshness check rejects every snapshot ("stale
		// committee snapshot: epoch X not within ±1 of current epoch Y"). Nested
		// key, so it needs an explicit BindEnv like the others.
		"consensus.committee_epoch_seconds": "JMDN_CONSENSUS_COMMITTEE_EPOCH_SECONDS",
	} {
		if err := v.BindEnv(key, env); err != nil {
			return nil, fmt.Errorf("binding %s: %w", env, err)
		}
	}

	// The file as written, read once for the checks below and the
	// rpc.did_registries issuers (nil without a config file).
	raw, err := readConfigFile(v.ConfigFileUsed())
	if err != nil {
		return nil, fmt.Errorf("reading config file %s: %w", v.ConfigFileUsed(), err)
	}
	// One setting written twice (in two letter cases, or nested and dotted):
	// viper keeps one of them and drops the other without a word, for letter
	// case a whole section included, so settings in the dropped one (consensus
	// heights among them) would run at another value or their defaults.
	if err := checkDuplicateSettings(raw); err != nil {
		return nil, fmt.Errorf("config file %s: %w", v.ConfigFileUsed(), err)
	}
	// A removed key must not be ignored silently: viper drops unknown keys, so
	// without this a stale setting would quietly mean "off" on this node while
	// the rest of the fleet runs it. Set to anything but its old off value, it
	// stops the node; at that off value it is ignored with a warning.
	warnings, err := checkRemovedKeys(v.ConfigFileUsed(), raw)
	if err != nil {
		return nil, err
	}

	// JMDN_RPC_DID_REGISTRIES is a list viper cannot decode into the
	// rpc.did_registries map, yet with AutomaticEnv viper hands its raw string
	// to Unmarshal whenever it knows that key, as it does when the file leaves
	// did_registries: empty. Parse it here, set an empty map as the override
	// (which wins over the variable), and apply the parsed list after Unmarshal.
	didRegistries, didRegistriesSet, err := didRegistriesFromEnv()
	if err != nil {
		return nil, err
	}
	var fileDIDRegistryIssuers map[string]bool
	if didRegistriesSet {
		v.Set("rpc.did_registries", map[string]any{})
	} else {
		// From the file: every issuer it names must load as an address.
		fileDIDRegistryIssuers = didRegistryIssuersInFile(raw)
		if err := refuseDIDRegistryValuesNotLoadable(v, fileDIDRegistryIssuers); err != nil {
			return nil, err
		}
	}

	// 6. Unmarshal into struct
	cfg := DefaultConfig()
	if err := v.Unmarshal(&cfg); err != nil {
		return nil, fmt.Errorf("unmarshalling config: %w", err)
	}
	normalizeThebeConfig(&cfg)
	if didRegistriesSet {
		// Replaces the file's entries rather than merging with them.
		cfg.RPC.DIDRegistries = didRegistries
		cfg.RPC.didRegistriesFromEnv = true
	} else if err := refuseDIDRegistriesNotLoaded(&cfg, fileDIDRegistryIssuers); err != nil {
		return nil, err
	}
	normalizeDIDRegistries(&cfg)

	// 7. Generic Map Merge for Services
	// Fix Viper's map unmarshaling bug: it replaces map values entirely instead of deep merging.
	// We use reflection to generically merge any zero-valued fields in the user config
	// with the values from the default config.
	defaultCfg := DefaultConfig()
	if cfg.Security.Services == nil {
		cfg.Security.Services = make(map[string]Policy)
	}
	for svcName, defaultPolicy := range defaultCfg.Security.Services {
		userPolicy, exists := cfg.Security.Services[svcName]
		if exists {
			cfg.Security.Services[svcName] = mergeStructs(userPolicy, defaultPolicy)
		} else {
			cfg.Security.Services[svcName] = defaultPolicy
		}
	}

	// Eagerly resolve token env vars so the hot path never calls os.Getenv
	cfg.Security.ResolveTokens()

	globalCfg = &cfg
	loadWarnings = warnings
	return &cfg, nil
}

// LoadWarnings returns the warnings of the last successful Load, for the caller
// to log once its logger is up (Load runs before it).
func LoadWarnings() []string {
	return append([]string(nil), loadWarnings...)
}

// IsLoaded reports whether Load() has populated the global config. Lets hot
// paths read optional settings without risking the Get() panic when config has
// not been loaded yet (e.g. early init, or tools that never call Load()).
func IsLoaded() bool { return globalCfg != nil }

// Get returns the loaded NodeConfig. Must be called after Load().
// Panics if Load() has not been called — this is intentional to catch
// initialization order bugs at startup, not in production traffic.
func Get() *NodeConfig {
	if globalCfg == nil {
		panic("settings.Get() called before settings.Load()")
	}
	return globalCfg
}

// LockingFromHeight returns consensus.locking_from_height, or 0 before config
// is loaded. It is the single source for the per-package lockingFromHeightFn
// seams (messaging, MessagePassing, BLS_Signer) so the read cannot drift
// between them. (#7)
func LockingFromHeight() uint64 {
	if !IsLoaded() {
		return 0
	}
	return Get().Consensus.LockingFromHeight
}

// RewardSplitFromHeight returns consensus.reward_split_from_height as
// configured, or 0 before config is loaded. Read by the boot check
// (messaging.ValidateRewardSplitConfig), which refuses any non-zero value in
// this release.
func RewardSplitFromHeight() uint64 {
	if !IsLoaded() {
		return 0
	}
	return Get().Consensus.RewardSplitFromHeight
}

// removedKey is a configuration key this release no longer accepts, with the
// environment variable that used to set it and what the operator should do:
// refuse when the node refuses to start, ignore in the warning for an ignored
// off value.
type removedKey struct {
	key, env, refuse, ignore string
	// offIgnored marks a former boolean switch whose off value (false, 0 or
	// empty, as the old release read it) behaves exactly like this release:
	// that value is ignored with a warning, and any other value stops the node.
	// Without it, any value stops the node.
	offIgnored bool
	// envOff reports whether a value of env is the old off value; nil means
	// switchOff, as for a value in the file.
	envOff func(string) bool
}

// rewardSplitUse is what replaces consensus.reward_split_enabled.
const rewardSplitUse = "consensus.reward_split_from_height: 0 (off; the only value this release accepts)"

// legacyFollowEnabledKey and legacyFollowEnabledEnv turned on legacy follow
// mode, which this release no longer has.
const (
	legacyFollowEnabledKey = "consensus.legacy_follow.enabled"
	legacyFollowEnabledEnv = "JMDN_CONSENSUS_LEGACY_FOLLOW_ENABLED"
)

// removedKeys lists keys this release no longer accepts. Each is a consensus
// setting whose meaning changed: honouring it, or ignoring a value that asks
// for something this release does not do, could put this node on a different
// rule from the rest of the fleet.
var removedKeys = []removedKey{
	{
		key:        "consensus.reward_split_enabled",
		env:        "JMDN_CONSENSUS_REWARD_SPLIT_ENABLED",
		refuse:     "remove it and set " + rewardSplitUse,
		ignore:     "remove it; use " + rewardSplitUse,
		offIgnored: true,
	},
	// Legacy follow mode let a node follow a sequencer running the previous
	// release; a node that still asks for it would run without it and stop
	// applying the blocks it was following. The rest of the
	// consensus.legacy_follow block is ignored like any unknown key. The
	// variable is off only when it reads as false (an empty value is not off),
	// as the release that removed the mode documented.
	{
		key:        legacyFollowEnabledKey,
		env:        legacyFollowEnabledEnv,
		refuse:     "legacy follow mode was removed; delete the consensus.legacy_follow block and unset the variable",
		ignore:     "legacy follow mode was removed; delete the consensus.legacy_follow block and unset the variable",
		offIgnored: true,
		envOff: func(val string) bool {
			on, err := strconv.ParseBool(strings.TrimSpace(val))
			return err == nil && !on
		},
	},
}

// checkRemovedKeys returns an error naming the replacement when a removed key
// is set in the config file (file, read as raw) or its environment variable is
// present (even empty), unless the key is offIgnored and every place that sets
// it holds its off value; then it returns one warning per key instead. Neither
// IsSet nor InConfig is used for the file: IsSet also reports defaults, and
// InConfig misses a key written with no value and sees only one of several
// forms of the key in one file (see readConfigFile).
func checkRemovedKeys(file string, raw map[string]any) ([]string, error) {
	var warnings []string
	for _, r := range removedKeys {
		var where []string
		vals := appendKeyValues(nil, raw, strings.ToLower(r.key))
		for _, val := range vals {
			if !r.offIgnored || !switchOff(val) {
				return nil, fmt.Errorf("%s in %s is no longer supported: %s", r.key, file, r.refuse)
			}
		}
		if len(vals) > 0 {
			where = append(where, file)
		}
		if val, ok := os.LookupEnv(r.env); ok {
			envOff := func(val string) bool { return switchOff(val) }
			if r.envOff != nil {
				envOff = r.envOff
			}
			if !r.offIgnored || !envOff(val) {
				return nil, fmt.Errorf("environment variable %s (%s) is no longer supported: %s", r.env, r.key, r.refuse)
			}
			where = append(where, "environment variable "+r.env)
		}
		if len(where) > 0 {
			warnings = append(warnings, fmt.Sprintf("%s is removed and ignored (set in %s): %s", r.key, strings.Join(where, " and "), r.ignore))
		}
	}
	return warnings, nil
}

// readConfigFile returns the config file at path as written, or nil for no
// file (path ""). It decodes the file with the yaml package and call viper's
// own yaml codec uses, but keeps what viper's view loses: viper lower-cases
// keys in place, so of two keys that differ only in letter case one silently
// replaces the other, and its longest-prefix Get returns one form of a key
// written both nested (consensus: {k: v}) and dotted (consensus.k: v)
// (checkDuplicateSettings refuses both). A check that must see every occurrence of a key
// (appendKeyValues) therefore cannot use v.Get or v.InConfig; v.Get also
// returns a non-empty environment variable first.
func readConfigFile(path string) (map[string]any, error) {
	if path == "" {
		return nil, nil
	}
	b, err := os.ReadFile(path) //nolint:gosec // the file viper itself just read
	if err != nil {
		return nil, err
	}
	raw := make(map[string]any)
	if err := yaml.Unmarshal(b, &raw); err != nil {
		return nil, err
	}
	return raw, nil
}

// checkDuplicateSettings returns an error naming the first two keys of raw,
// the config file as written, that set the same setting: two keys that differ
// only in letter case in one mapping (consensus: next to Consensus:), or a
// setting written both nested and dotted (consensus: {x: 1} next to
// consensus.x: 2), at any depth, equal values included. viper keeps one of
// them and ignores the other, so jmdn would silently run one of two values.
// Two sections of one setting held by different mappings (consensus.flags:
// {a: 1} next to consensus: {flags: {b: 2}}) are not a duplicate: viper reads
// both, so only a setting below them written in both is refused, as is a
// section next to a value of the same setting.
func checkDuplicateSettings(raw map[string]any) error {
	w := settingsWalk{seen: make(map[string]seenKey), held: make(map[heldKey]writtenKey)}
	return w.walk(raw, "", "")
}

// settingsWalk is the state of one checkDuplicateSettings walk: the first key
// found for each setting, which mappings already hold a key for it, and the
// number of mappings walked so far.
type settingsWalk struct {
	seen     map[string]seenKey
	held     map[heldKey]writtenKey
	mappings int
}

// heldKey is a setting in one mapping of the file.
type heldKey struct {
	setting string
	mapping int
}

// writtenKey is a key as written in the config file and where it is.
type writtenKey struct{ name, at string }

func (k writtenKey) String() string {
	if k.at == "" {
		return fmt.Sprintf("%q (at the top level)", k.name)
	}
	return fmt.Sprintf("%q (under %s)", k.name, k.at)
}

// seenKey is the first key found for a setting: where it is written and
// whether its value is a section (a mapping).
type seenKey struct {
	writtenKey
	section bool
}

// walk records, by setting path (lower-case, dot-separated), every key node
// holds: canon is node's setting path and at its path as written ("" for the
// top level). It walks maps and lists as viper's key lower-casing does; a
// non-string key is named with %v, as viper names it (through cast) for every
// key that can spell a setting.
func (w *settingsWalk) walk(node any, canon, at string) error {
	type entry struct {
		name string
		val  any
	}
	var entries []entry
	switch n := node.(type) {
	case map[string]any:
		for k, v := range n {
			entries = append(entries, entry{k, v})
		}
	case map[any]any:
		for k, v := range n {
			entries = append(entries, entry{fmt.Sprintf("%v", k), v})
		}
	case []any:
		for i, v := range n {
			idx := fmt.Sprintf("[%d]", i)
			if err := w.walk(v, canon+idx, at+idx); err != nil {
				return err
			}
		}
		return nil
	default:
		return nil
	}
	mapping := w.mappings
	w.mappings++
	// Sorted, so the error names the same pair on every run.
	sort.Slice(entries, func(i, j int) bool { return entries[i].name < entries[j].name })
	for _, e := range entries {
		setting := strings.ToLower(e.name)
		if canon != "" {
			setting = canon + "." + setting
		}
		key := writtenKey{e.name, at}
		section := isMapping(e.val)
		// Each leading part of a dotted key is a section of that setting
		// (consensus.x: 1 makes consensus a section). A null or scalar key for
		// it (a consensus: with every line commented out) is refused: viper
		// then reads that key over the dotted one on some starts. The part is
		// not held by this mapping, so two dotted siblings still load.
		for i := strings.Index(e.name, "."); i >= 0; i = nextDot(e.name, i) {
			prefix := strings.ToLower(e.name[:i])
			if canon != "" {
				prefix = canon + "." + prefix
			}
			if other, ok := w.seen[prefix]; !ok {
				w.seen[prefix] = seenKey{key, true}
			} else if !other.section {
				return duplicateSettingError(other.writtenKey, key, prefix)
			}
		}
		// A second key for a setting is refused when its own mapping already
		// holds one (viper keeps one of the two), or when either is a value
		// rather than a section. Sections held by different mappings are read
		// in full, so the walk goes on into each.
		if other, ok := w.seen[setting]; !ok {
			w.seen[setting] = seenKey{key, section}
		} else if prev, same := w.held[heldKey{setting, mapping}]; same {
			return duplicateSettingError(prev, key, setting)
		} else if !other.section || !section {
			return duplicateSettingError(other.writtenKey, key, setting)
		}
		w.held[heldKey{setting, mapping}] = key
		// A dotted key is quoted in the written path, so the two spellings of
		// one section read apart: under consensus.flags vs "consensus.flags".
		path := e.name
		if strings.Contains(path, ".") {
			path = strconv.Quote(path)
		}
		if at != "" {
			path = at + "." + path
		}
		if err := w.walk(e.val, setting, path); err != nil {
			return err
		}
	}
	return nil
}

func duplicateSettingError(first, second writtenKey, setting string) error {
	return fmt.Errorf("keys %s and %s both set %s; jmdn reads keys regardless of letter case and of nested or dotted form, and would keep only one of them, ignoring the other: merge them into one", first, second, setting)
}

// nextDot returns the index of the next "." in s after index i, or -1.
func nextDot(s string, i int) int {
	if j := strings.Index(s[i+1:], "."); j >= 0 {
		return i + 1 + j
	}
	return -1
}

// isMapping reports whether v is a yaml mapping as decoded.
func isMapping(v any) bool {
	switch v.(type) {
	case map[string]any, map[any]any:
		return true
	}
	return false
}

// appendKeyValues appends to out every value node holds for the lower-case,
// dot-separated key: a map entry whose lower-cased name is the whole key, or
// one whose name is a leading part of it, searched for the rest. This mirrors
// viper's path-prefix lookup, without stopping at the first match.
func appendKeyValues(out []any, node any, key string) []any {
	visit := func(name string, val any) {
		name = strings.ToLower(name)
		switch {
		case name == key:
			out = append(out, val)
		case strings.HasPrefix(key, name+"."):
			out = appendKeyValues(out, val, key[len(name)+1:])
		}
	}
	switch m := node.(type) {
	case map[string]any:
		for name, val := range m {
			visit(name, val)
		}
	case map[any]any:
		// A nested map that also has a non-string key (yaml decodes such a
		// map this way). Only its string keys can spell a part of key.
		for name, val := range m {
			if s, ok := name.(string); ok {
				visit(s, val)
			}
		}
	}
	return out
}

// switchOff reports whether val is a boolean switch's off value as viper's
// weakly typed decoding read it in the old release: null, false, an empty
// string, a string strconv.ParseBool reads as false, or a zero number. Any
// other value, including one that does not parse, is not off.
func switchOff(val any) bool {
	switch x := val.(type) {
	case nil:
		return true
	case bool:
		return !x
	case string:
		if x == "" {
			return true
		}
		b, err := strconv.ParseBool(x)
		return err == nil && !b
	case int:
		return x == 0
	case int64:
		return x == 0
	case uint64:
		return x == 0
	case float64:
		return x == 0
	}
	return false
}

// setDefaults maps DefaultConfig values into viper keys so that
// environment variables and config file merging work correctly.
func setDefaults(v *viper.Viper) {
	d := DefaultConfig()

	// Node
	v.SetDefault("node.alias", d.Node.Alias)

	// Network
	v.SetDefault("network.chain_id", d.Network.ChainID)
	v.SetDefault("network.seednode", d.Network.SeedNode)
	v.SetDefault("network.mempool", d.Network.Mempool)
	v.SetDefault("network.yggdrasil", d.Network.Yggdrasil)
	v.SetDefault("network.heartbeat_interval", d.Network.HeartbeatInterval)
	// Registered so JMDN_NETWORK_ENVIRONMENT reaches it (AutomaticEnv only
	// covers keys viper already knows).
	v.SetDefault("network.environment", d.Network.Environment)

	// Ports
	v.SetDefault("ports.api", d.Ports.API)
	v.SetDefault("ports.blockgen", d.Ports.BlockGen)
	v.SetDefault("ports.blockgrpc", d.Ports.BlockGRPC)
	v.SetDefault("ports.cli", d.Ports.CLI)
	v.SetDefault("ports.did", d.Ports.DID)
	v.SetDefault("ports.facade", d.Ports.Facade)
	v.SetDefault("ports.thebe_debug", d.Ports.ThebeDebug)
	v.SetDefault("ports.ws", d.Ports.WS)
	v.SetDefault("ports.smart", d.Ports.Smart)
	v.SetDefault("ports.metrics", d.Ports.Metrics)
	v.SetDefault("ports.profiler", d.Ports.Profiler)

	// Binds
	v.SetDefault("binds.api", d.Binds.API)
	v.SetDefault("binds.blockgen", d.Binds.BlockGen)
	v.SetDefault("binds.blockgrpc", d.Binds.BlockGRPC)
	v.SetDefault("binds.cli", d.Binds.CLI)
	v.SetDefault("binds.did", d.Binds.DID)
	v.SetDefault("binds.facade", d.Binds.Facade)
	v.SetDefault("binds.thebe_debug", d.Binds.ThebeDebug)
	v.SetDefault("binds.ws", d.Binds.WS)
	v.SetDefault("binds.smart", d.Binds.Smart)
	v.SetDefault("binds.metrics", d.Binds.Metrics)
	v.SetDefault("binds.profiler", d.Binds.Profiler)

	// Database
	v.SetDefault("database.redis.url", d.Database.Redis.URL)
	v.SetDefault("database.redis.password", d.Database.Redis.Password)

	// Thebe
	v.SetDefault("thebe.enabled", d.Thebe.Enabled)
	v.SetDefault("thebe.kv_path", d.Thebe.KVPath)
	v.SetDefault("thebe.sql_dsn", d.Thebe.SQLDSN)
	v.SetDefault("thebe.redis_url", d.Thebe.RedisURL)
	v.SetDefault("thebe.stream_name", d.Thebe.StreamName)
	v.SetDefault("thebe.max_len", d.Thebe.MaxLen)
	v.SetDefault("thebe.group_name", d.Thebe.GroupName)
	v.SetDefault("thebe.pools.write", d.Thebe.Pools.Write)
	v.SetDefault("thebe.pools.read", d.Thebe.Pools.Read)
	v.SetDefault("thebe.pools.sync", d.Thebe.Pools.Sync)
	v.SetDefault("thebe.cdc.omit_columns", d.Thebe.CDC.OmitColumns)

	// Logging
	v.SetDefault("logging.level", d.Logging.Level)
	v.SetDefault("logging.development", d.Logging.Development)
	v.SetDefault("logging.service_name", d.Logging.ServiceName)

	// Logging > Console
	v.SetDefault("logging.console.enabled", d.Logging.Console.Enabled)
	v.SetDefault("logging.console.format", d.Logging.Console.Format)
	v.SetDefault("logging.console.color", d.Logging.Console.Color)
	v.SetDefault("logging.console.errors_to_stderr", d.Logging.Console.ErrorsToStderr)

	// Logging > File
	v.SetDefault("logging.file.enabled", d.Logging.File.Enabled)
	v.SetDefault("logging.file.path", d.Logging.File.Path)
	v.SetDefault("logging.file.max_size_mb", d.Logging.File.MaxSizeMB)
	v.SetDefault("logging.file.max_age_days", d.Logging.File.MaxAgeDays)
	v.SetDefault("logging.file.max_backups", d.Logging.File.MaxBackups)
	v.SetDefault("logging.file.compress", d.Logging.File.Compress)

	// Logging > OTEL
	v.SetDefault("logging.otel.enabled", d.Logging.OTEL.Enabled)
	v.SetDefault("logging.otel.endpoint", d.Logging.OTEL.Endpoint)
	v.SetDefault("logging.otel.protocol", d.Logging.OTEL.Protocol)
	v.SetDefault("logging.otel.insecure", d.Logging.OTEL.Insecure)
	v.SetDefault("logging.otel.headers", d.Logging.OTEL.Headers)
	v.SetDefault("logging.otel.username", d.Logging.OTEL.Username)
	v.SetDefault("logging.otel.password", d.Logging.OTEL.Password)
	v.SetDefault("logging.otel.batch_size", d.Logging.OTEL.BatchSize)
	v.SetDefault("logging.otel.export_interval", d.Logging.OTEL.ExportInterval)
	v.SetDefault("logging.otel.level", d.Logging.OTEL.Level)

	// Logging > Tracing
	v.SetDefault("logging.tracing.enabled", d.Logging.Tracing.Enabled)
	v.SetDefault("logging.tracing.sampler", d.Logging.Tracing.Sampler)

	// Features
	v.SetDefault("features.use_legacy_bft", d.Features.UseLegacyBFT)
	v.SetDefault("features.grotrack", d.Features.GROTrack)
	v.SetDefault("features.enable_solc_compile", d.Features.EnableSolcCompile)
	v.SetDefault("features.enable_debug_trace", d.Features.EnableDebugTrace)
	v.SetDefault("features.grouped_apply_commit", d.Features.GroupedApplyCommit)

	// FastSync
	v.SetDefault("contracts.enabled", d.Contracts.Enabled)
	v.SetDefault("fastsync.enabled", d.FastSync.Enabled)
	v.SetDefault("fastsync.enable_pulling", d.FastSync.EnablePulling)
	v.SetDefault("fastsync.enable_catchup", d.FastSync.EnableCatchup)
	v.SetDefault("fastsync.sync_timeout", d.FastSync.SyncTimeout)
	v.SetDefault("fastsync.catch_up_from_block", d.FastSync.CatchUpFromBlock)
	v.SetDefault("fastsync.sync_check_interval", d.FastSync.SyncCheckInterval)

	// Security
	v.SetDefault("security.enabled", d.Security.Enabled)
	v.SetDefault("security.strict_posture", d.Security.StrictPosture)
	v.SetDefault("security.allow_unprotected_txs", d.Security.AllowUnprotectedTxs)
	v.SetDefault("security.cert_dir", d.Security.CertDir)
	v.SetDefault("security.ip_cache_size", d.Security.IPCacheSize)
	v.SetDefault("security.global_rate_limit", d.Security.GlobalRateLimit)
	v.SetDefault("security.global_burst", d.Security.GlobalBurst)
	v.SetDefault("security.trust_forwarded_headers", d.Security.TrustForwardedHeaders)
	v.SetDefault("security.trusted_proxies", d.Security.TrustedProxies)
	v.SetDefault("security.cloudflare_proxies", d.Security.CloudflareProxies)
	v.SetDefault("security.trusted_clients", d.Security.TrustedClients)
	v.SetDefault("security.explorer_api_key", d.Security.ExplorerAPIKey)
	v.SetDefault("security.jwt_secret", d.Security.JWTSecret)
	v.SetDefault("security.admin_token", d.Security.AdminToken)

	// Register defaults for all predefined Security Services so Viper can pick up ENV overrides
	for svcName, policy := range d.Security.Services {
		prefix := "security.services." + svcName + "."
		v.SetDefault(prefix+"tls", policy.TLS)
		v.SetDefault(prefix+"auth_type", string(policy.AuthType))
		v.SetDefault(prefix+"token_env", policy.TokenEnv)
		v.SetDefault(prefix+"rate_limit", policy.RateLimit)
		v.SetDefault(prefix+"burst", policy.Burst)
		v.SetDefault(prefix+"cert_file", policy.CertFile)
		v.SetDefault(prefix+"key_file", policy.KeyFile)
		v.SetDefault(prefix+"ca_file", policy.CAFile)
	}

	// Selection (VRF key material — no safe default; empty is rejected at use)
	v.SetDefault("selection.mnemonic", d.Selection.Mnemonic)
	v.SetDefault("selection.salt", d.Selection.Salt)

	// Consensus
	v.SetDefault("consensus.block_buddy", d.Consensus.BlockBuddy)
	v.SetDefault("consensus.seed_authority_bls_pub", d.Consensus.SeedAuthorityBLSPub)
	v.SetDefault("consensus.sequencer_pinned_peer_id", d.Consensus.SequencerPinnedPeerID)
	v.SetDefault("consensus.sync_certificate_required_from", d.Consensus.SyncCertificateRequiredFrom)
	v.SetDefault("consensus.committee_epoch_seconds", d.Consensus.CommitteeEpochSeconds)
	v.SetDefault("consensus.committee_epoch_blocks", d.Consensus.CommitteeEpochBlocks)
	v.SetDefault("consensus.require_pinned_committee", d.Consensus.RequirePinnedCommittee)
	v.SetDefault("consensus.committee_anchor_activation_height", d.Consensus.CommitteeAnchorActivationHeight)
	v.SetDefault("consensus.compact_certificate_from_height", d.Consensus.CompactCertificateFromHeight)
	v.SetDefault("consensus.locking_from_height", d.Consensus.LockingFromHeight)
	v.SetDefault("consensus.header_binding_from_height", d.Consensus.HeaderBindingFromHeight)
	v.SetDefault("consensus.header_addresses", d.Consensus.HeaderAddresses)
	v.SetDefault("consensus.block_timestamp_max_future_seconds", d.Consensus.BlockTimestampMaxFutureSeconds)
	v.SetDefault("consensus.vote_period_min_round_seconds", d.Consensus.VotePeriodMinRoundSeconds)
	v.SetDefault("consensus.vote_period_slack", d.Consensus.VotePeriodSlack)
	v.SetDefault("consensus.period_cap_raise_from_height", d.Consensus.PeriodCapRaiseFromHeight)
	v.SetDefault("consensus.new_recipient_gas_from_height", d.Consensus.NewRecipientGasFromHeight)
	v.SetDefault("consensus.evm_unstamped_account_revert_height", d.Consensus.EVMUnstampedAccountRevertHeight)
	v.SetDefault("consensus.contract_value_rules_height", d.Consensus.ContractValueRulesHeight)
	v.SetDefault("consensus.tx_gas_rules_height", d.Consensus.TxGasRulesHeight)
	v.SetDefault("consensus.committee_strict_boundary", d.Consensus.CommitteeStrictBoundary)
	v.SetDefault("consensus.max_validators", d.Consensus.MaxValidators)
	v.SetDefault("consensus.p2p", d.Consensus.P2P)
	v.SetDefault("consensus.reward_address", d.Consensus.RewardAddress)
	v.SetDefault("consensus.reward_split_from_height", d.Consensus.RewardSplitFromHeight)
	// Consensus flags (YAML home for the former env-only switches). Registering
	// them also makes the viper-derived JMDN_CONSENSUS_FLAGS_<KEY> env names
	// work; the LEGACY names (JMDN_COMMITTEE_V2 etc.) are honoured by
	// nodeboot.ApplyConsensusFlags with their original parsers and take precedence.
	f := d.Consensus.Flags
	v.SetDefault("consensus.flags.committee_snapshot_anchor", f.CommitteeSnapshotAnchor)
	v.SetDefault("consensus.flags.committee_v2", f.CommitteeV2)
	v.SetDefault("consensus.flags.reject_legacy_votes", f.RejectLegacyVotes)
	v.SetDefault("consensus.flags.enforce_committee_registry", f.EnforceCommitteeRegistry)
	v.SetDefault("consensus.flags.enforce_block_linkage", f.EnforceBlockLinkage)
	v.SetDefault("consensus.flags.enforce_body_binding", f.EnforceBodyBinding)
	v.SetDefault("consensus.flags.agg_cert", f.AggCert)
	v.SetDefault("consensus.flags.enforce_slot_recovery_gate", f.EnforceSlotRecoveryGate)
	v.SetDefault("consensus.flags.enforce_sync_gate", f.EnforceSyncGate)
	v.SetDefault("consensus.flags.emit_block_bound_votes", f.EmitBlockBoundVotes)
	v.SetDefault("consensus.flags.validator_voter_set", f.ValidatorVoterSet)
	v.SetDefault("consensus.flags.validator_vote_ingest", f.ValidatorVoteIngest)
	v.SetDefault("consensus.flags.emit_committee_bls", f.EmitCommitteeBLS)
	v.SetDefault("consensus.flags.allow_new_receiver_accounts", f.AllowNewReceiverAccounts)
	v.SetDefault("consensus.flags.block_gossip", f.BlockGossip)
	v.SetDefault("consensus.flags.trust_sequencer_certificate", f.TrustSequencerCertificate)
	v.SetDefault("consensus.flags.finalize_cert_only", f.FinalizeCertOnly)
	v.SetDefault("consensus.flags.vote_crdt_compact_k", f.VoteCRDTCompactK)

	// Reputation
	v.SetDefault("reputation.observe", d.Reputation.Observe)
	v.SetDefault("reputation.push_interval_seconds", d.Reputation.PushIntervalSeconds)
	v.SetDefault("reputation.push_suspend", d.Reputation.PushSuspend)
	v.SetDefault("reputation.store_path", d.Reputation.StorePath)

	// Alerts
	v.SetDefault("alerts.url", d.Alerts.URL)
	v.SetDefault("alerts.api_key", d.Alerts.APIKey)
	v.SetDefault("alerts.chat_id", d.Alerts.ChatID)
	v.SetDefault("alerts.http_timeout", d.Alerts.HTTPTimeout)

	// Orchestrator callback (consensus-rejection reports)
	v.SetDefault("orchestrator.url", d.Orchestrator.URL)
	v.SetDefault("orchestrator.api_key", d.Orchestrator.APIKey)
	v.SetDefault("orchestrator.http_timeout", d.Orchestrator.HTTPTimeout)
	v.SetDefault("orchestrator.max_attempts", d.Orchestrator.MaxAttempts)

	// Transaction status resolution (default-off)
	v.SetDefault("tx_status.enabled", d.TxStatus.Enabled)
	v.SetDefault("tx_status.submit_record_ttl", d.TxStatus.SubmitRecordTTL)
	v.SetDefault("tx_status.submit_record_capacity", d.TxStatus.SubmitRecordCapacity)
	v.SetDefault("tx_status.mempool_timeout", d.TxStatus.MempoolTimeout)
	v.SetDefault("tx_status.chain_timeout", d.TxStatus.ChainTimeout)
	v.SetDefault("tx_status.negative_cache_ttl", d.TxStatus.NegativeCacheTTL)
	v.SetDefault("tx_status.negative_cache_size", d.TxStatus.NegativeCacheSize)
	v.SetDefault("tx_status.rate_limit_per_sec", d.TxStatus.RateLimitPerSec)
	v.SetDefault("tx_status.rate_limit_burst", d.TxStatus.RateLimitBurst)
	v.SetDefault("tx_status.breaker_failure_threshold", d.TxStatus.BreakerFailureThreshold)
	v.SetDefault("tx_status.breaker_cooldown", d.TxStatus.BreakerCooldown)
	v.SetDefault("tx_status.pending_tx_by_hash", d.TxStatus.PendingTxByHash)
	v.SetDefault("rpc.logs.max_block_span", d.RPC.Logs.MaxBlockSpan)
	v.SetDefault("rpc.logs.max_results", d.RPC.Logs.MaxResults)
	v.SetDefault("rpc.logs.max_scan_blocks", d.RPC.Logs.MaxScanBlocks)
	v.SetDefault("rpc.logs.max_addresses", d.RPC.Logs.MaxAddresses)
	v.SetDefault("rpc.batch.max_size", d.RPC.Batch.MaxSize)
	v.SetDefault("rpc.batch.max_concurrency", d.RPC.Batch.MaxConcurrency)

	// Chain-head checkpoint (committee-signed anchor).
	v.SetDefault("checkpoint.enabled", d.Checkpoint.Enabled)
	v.SetDefault("checkpoint.boot_fail_closed", d.Checkpoint.BootFailClosed)
	v.SetDefault("checkpoint.cadence_blocks", d.Checkpoint.CadenceBlocks)
	v.SetDefault("checkpoint.floor_file", d.Checkpoint.FloorFile)
	v.SetDefault("checkpoint.min_seq", d.Checkpoint.MinSeq)
	v.SetDefault("checkpoint.signer_bls_pub", d.Checkpoint.SignerBLSPub)
	v.SetDefault("checkpoint.background_full_verify", d.Checkpoint.BackgroundFullVerify)

	// Storage
	v.SetDefault("storage.profile", d.Storage.Profile)
	v.SetDefault("storage.light_keep_blocks", d.Storage.LightKeepBlocks)
	v.SetDefault("storage.prune_interval", d.Storage.PruneInterval)
	v.SetDefault("storage.min_free_mb", d.Storage.MinFreeMB)
	v.SetDefault("storage.watch_paths", d.Storage.WatchPaths)
	v.SetDefault("storage.halt_file", d.Storage.HaltFile)
}

// mergeStructs merges src into dest generically.
// If a field in dest is its zero value, it takes the value from src.
func mergeStructs[T any](dest, src T) T {
	vDest := reflect.ValueOf(&dest).Elem()
	vSrc := reflect.ValueOf(src)

	for i := 0; i < vDest.NumField(); i++ {
		field := vDest.Field(i)
		if field.CanSet() && field.IsZero() {
			field.Set(vSrc.Field(i))
		}
	}
	return dest
}

func normalizeThebeConfig(cfg *NodeConfig) {
	if cfg == nil {
		return
	}
	cfg.Thebe.StreamName = strings.TrimSpace(cfg.Thebe.StreamName)
	if cfg.Thebe.StreamName == "" {
		cfg.Thebe.StreamName = "thebedb.events"
	}
	cfg.Thebe.GroupName = strings.TrimSpace(cfg.Thebe.GroupName)
	if cfg.Thebe.GroupName == "" {
		cfg.Thebe.GroupName = "projector"
	}
	if cfg.Thebe.MaxLen <= 0 {
		cfg.Thebe.MaxLen = 1000
	}
}

// VotePeriodPace returns the consensus.vote_period_* bound as (minimum round
// duration, slack), with the compiled defaults when no config is loaded.
func VotePeriodPace() (time.Duration, uint64) {
	c := DefaultConfig().Consensus
	if IsLoaded() {
		c = Get().Consensus
	}
	return time.Duration(c.VotePeriodMinRoundSeconds) * time.Second, c.VotePeriodSlack
}
