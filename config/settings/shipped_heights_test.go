package settings

import (
	"os"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/spf13/viper"
)

// mainnetHeight reads one consensus activation height from loaded settings.
// Every key the bootstrap's EXPECT_CONSENSUS lists must have an entry here.
var mainnetHeight = map[string]func(ConsensusSettings) uint64{
	"compact_certificate_from_height":     func(c ConsensusSettings) uint64 { return c.CompactCertificateFromHeight },
	"locking_from_height":                 func(c ConsensusSettings) uint64 { return c.LockingFromHeight },
	"header_binding_from_height":          func(c ConsensusSettings) uint64 { return c.HeaderBindingFromHeight },
	"period_cap_raise_from_height":        func(c ConsensusSettings) uint64 { return c.PeriodCapRaiseFromHeight },
	"new_recipient_gas_from_height":       func(c ConsensusSettings) uint64 { return c.NewRecipientGasFromHeight },
	"evm_unstamped_account_revert_height": func(c ConsensusSettings) uint64 { return c.EVMUnstampedAccountRevertHeight },
	"contract_value_rules_height":         func(c ConsensusSettings) uint64 { return c.ContractValueRulesHeight },
	"tx_gas_rules_height":                 func(c ConsensusSettings) uint64 { return c.TxGasRulesHeight },
	"reward_split_from_height":            func(c ConsensusSettings) uint64 { return c.RewardSplitFromHeight },
	"sync_certificate_required_from":      func(c ConsensusSettings) uint64 { return c.SyncCertificateRequiredFrom },
	"committee_anchor_activation_height":  func(c ConsensusSettings) uint64 { return c.CommitteeAnchorActivationHeight },
	"committee_epoch_seconds":             func(c ConsensusSettings) uint64 { return uint64(c.CommitteeEpochSeconds) },
}

// The heights and committee settings mainnet (chain_id 7000700) runs with.
// The heights are reached on the chain, so they never change. tx_gas_rules_height is not pinned here: its
// activation height is set when a release is tagged, and the test below only
// requires the shipped files and the bootstrap to agree on it.
var mainnetHeights = map[string]uint64{
	"compact_certificate_from_height":     22500,
	"locking_from_height":                 0,
	"header_binding_from_height":          24800,
	"period_cap_raise_from_height":        22464,
	"new_recipient_gas_from_height":       0,
	"evm_unstamped_account_revert_height": 22464,
	"contract_value_rules_height":         29050,
	"reward_split_from_height":            0,
	"sync_certificate_required_from":      22464,
	"committee_anchor_activation_height":  22480,
	"committee_epoch_seconds":             300,
}

// Mainnet's header addresses: the orchestrator's coinbase and zkvm address,
// carried by every block from header_binding_from_height on.
var mainnetHeaderAddresses = []HeaderAddressRange{{
	FromHeight: 24800,
	Coinbase:   "0x7B6D0f267e869355D46D3407102429e260C8f7dF",
	ZKVM:       "0x7B6D0f267e869355D46D3407102429e260C8f7dF",
}}

// mainnetCommitteeEpochBlocks is the selection-period length mainnet runs:
// the compiled default, which the fleet does not override. With the anchor
// height it decides which blocks carry the committee anchor, so a different
// value stops a node following the chain. The profiles leave the key unset.
const mainnetCommitteeEpochBlocks = 20

// The mainnet profiles, as jmdn reads them.
var mainnetProfiles = []string{"jmdn_default.yaml", "jmdn_exchange.yaml"}

func loadShippedConsensus(t *testing.T, name string) (*viper.Viper, ConsensusSettings) {
	t.Helper()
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
	return v, cfg.Consensus
}

// bootstrapExpectConsensus returns the default EXPECT_CONSENSUS of the v3
// node bootstrap: the heights a node it builds must carry.
func bootstrapExpectConsensus(t *testing.T) map[string]string {
	t.Helper()
	b, err := os.ReadFile(repoFile(t, "Scripts/jmdn_v3base_node_bootstrap.sh"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^EXPECT_CONSENSUS="\$\{EXPECT_CONSENSUS:-([^}"]*)\}"$`).FindAllSubmatch(b, -1)
	if len(m) != 1 {
		t.Fatalf("expected one EXPECT_CONSENSUS default in the bootstrap, found %d", len(m))
	}
	out := map[string]string{}
	for _, pair := range strings.Fields(string(m[0][1])) {
		key, val, ok := strings.Cut(pair, "=")
		if !ok {
			t.Fatalf("EXPECT_CONSENSUS entry %q is not key=value", pair)
		}
		if _, dup := out[key]; dup {
			t.Fatalf("EXPECT_CONSENSUS lists %s twice", key)
		}
		out[key] = val
	}
	return out
}

// The mainnet profiles carry mainnet's activation heights, each written out
// (so a change of a compiled default cannot move it), and agree with the
// bootstrap on every height it checks. A node started from either file then
// applies blocks the way the fleet does.
func TestShippedMainnetHeights(t *testing.T) {
	expect := bootstrapExpectConsensus(t)
	for key := range expect {
		if mainnetHeight[key] == nil {
			t.Errorf("EXPECT_CONSENSUS lists %s, which this test does not read: add it to mainnetHeight", key)
		}
	}
	for key := range mainnetHeights {
		if mainnetHeight[key] == nil {
			t.Errorf("mainnetHeights pins %s, which this test does not read: add it to mainnetHeight", key)
		}
	}
	if got := DefaultConfig().Consensus.CommitteeEpochBlocks; got != mainnetCommitteeEpochBlocks {
		t.Errorf("compiled consensus.committee_epoch_blocks = %d, mainnet runs %d", got, mainnetCommitteeEpochBlocks)
	}
	for _, name := range mainnetProfiles {
		v, c := loadShippedConsensus(t, name)
		if c.CommitteeEpochBlocks != mainnetCommitteeEpochBlocks {
			t.Errorf("%s: consensus.committee_epoch_blocks = %d, mainnet runs %d (leave it unset)", name, c.CommitteeEpochBlocks, mainnetCommitteeEpochBlocks)
		}
		for key, get := range mainnetHeight {
			if !v.InConfig("consensus." + key) {
				t.Errorf("%s: consensus.%s is not written out; list it with mainnet's value", name, key)
			}
			got := get(c)
			if want, ok := mainnetHeights[key]; ok && got != want {
				t.Errorf("%s: consensus.%s = %d, mainnet runs %d", name, key, got, want)
			}
			if want, ok := expect[key]; ok && strconv.FormatUint(got, 10) != want {
				t.Errorf("%s: consensus.%s = %d, the bootstrap's EXPECT_CONSENSUS has %s", name, key, got, want)
			}
		}
		if !reflect.DeepEqual(c.HeaderAddresses, mainnetHeaderAddresses) {
			t.Errorf("%s: consensus.header_addresses = %+v, mainnet runs %+v", name, c.HeaderAddresses, mainnetHeaderAddresses)
		}
		// Operator-supplied: never shipped.
		if c.SeedAuthorityBLSPub != "" || c.SequencerPinnedPeerID != "" {
			t.Errorf("%s: seed_authority_bls_pub and sequencer_pinned_peer_id must ship empty", name)
		}
	}
	// The bootstrap agrees with the pinned values too.
	for key, want := range mainnetHeights {
		if got, ok := expect[key]; ok && got != strconv.FormatUint(want, 10) {
			t.Errorf("EXPECT_CONSENSUS %s=%s, mainnet runs %d", key, got, want)
		}
	}
}
