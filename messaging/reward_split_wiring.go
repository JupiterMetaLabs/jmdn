package messaging

// Activation of the buddy staking-reward split (fee_recipients.go,
// docs/STAKING-REWARDS-DESIGN.md) by block height: consensus.
// reward_split_from_height. The rule is per height, never a node-wide switch:
// every node that applies block N (sequencer build, live receive, catch-up
// sync) asks RewardSplitActive(N), so all of them apply the same rule to the
// same block whatever order they were restarted in, and blocks below the
// height are never re-checked against reward addresses bound later.

import (
	"fmt"

	"gossipnode/config/settings"
)

// rewardSplitFromHeightFn reads consensus.reward_split_from_height; a seam for
// tests. Delegates to settings.RewardSplitFromHeight so the read is defined
// once.
var rewardSplitFromHeightFn = settings.RewardSplitFromHeight

// SetRewardSplitFromHeightForTest makes the reward split active from height
// from in other packages' tests and returns a function that restores the
// previous seam. 0 = off. Not for production use.
func SetRewardSplitFromHeightForTest(from uint64) (restore func()) {
	prev := rewardSplitFromHeightFn
	rewardSplitFromHeightFn = func() uint64 { return from }
	return func() { rewardSplitFromHeightFn = prev }
}

// RewardSplitActive reports whether block height carries the reward split:
// consensus.reward_split_from_height is set and height is at or above it.
// Below it (and always while it is 0) a block must carry no FeeRecipients.
func RewardSplitActive(height uint64) bool {
	from := rewardSplitFromHeightFn()
	return from > 0 && height >= from
}

// ValidateRewardSplitConfig refuses a reward_split_from_height the split cannot
// run at safely. 0 (off) always passes. Otherwise, at the first split height H:
//
//   - header binding is on and H >= header_binding_from_height, so the split
//     is covered by the ConsensusHash the committee signs (Security/
//     consensus_fields_hash.go) and a relay or sync peer cannot alter it;
//   - the selection period of H-1 is chain-anchored, so the reward addresses
//     of every split block come from an anchored snapshot on the chain
//     (AnchoredRewardAddressesForHeight), the same on every node whenever it
//     applies the block, never from the seed's current snapshot;
//   - compact certificates are on and H-1 >= compact_certificate_from_height,
//     so the signers paid for H-1 and later blocks are only those whose
//     signatures verify against the anchored pool (strictRewardSigners), and
//     a split whose pool cannot be read is refused on build, receive and
//     sync rather than paid to signers that were never checked;
//   - committee v2 and thebe are on: the anchored pool and the stored
//     certificates the split reads exist only there.
func ValidateRewardSplitConfig() error {
	from := rewardSplitFromHeightFn()
	if from == 0 {
		return nil
	}
	hb := headerBindingFromHeightFn()
	if hb == 0 {
		return fmt.Errorf("consensus.reward_split_from_height %d needs header binding on (consensus.header_binding_from_height is 0): the split must be covered by the consensus hash the committee signs", from)
	}
	if from < hb {
		return fmt.Errorf("consensus.reward_split_from_height %d is below consensus.header_binding_from_height %d: the split of blocks below that height is not covered by the consensus hash", from, hb)
	}
	if !periodIsAnchored(EpochForHeight(from - 1)) {
		return fmt.Errorf("consensus.reward_split_from_height %d: the selection period of block %d is not chain-anchored (consensus.committee_anchor_activation_height); the reward addresses must come from an anchored snapshot", from, from-1)
	}
	cc := compactCertFromHeight()
	if cc == 0 {
		return fmt.Errorf("consensus.reward_split_from_height %d needs compact certificates on (consensus.compact_certificate_from_height is 0): the signers paid must be those verified against the anchored pool", from)
	}
	if from-1 < cc {
		return fmt.Errorf("consensus.reward_split_from_height %d must be above consensus.compact_certificate_from_height %d: block %d pays the signers of block %d, whose certificate is read without the verified-signer rule", from, cc, from, from-1)
	}
	if !CommitteeV2Enabled {
		return fmt.Errorf("consensus.reward_split_from_height %d needs committee v2 (consensus.flags.committee_v2 / JMDN_COMMITTEE_V2)", from)
	}
	if !thebeEnabledFn() {
		return fmt.Errorf("consensus.reward_split_from_height %d needs thebe.enabled (stored certificates and committee anchors are read from it)", from)
	}
	return nil
}
