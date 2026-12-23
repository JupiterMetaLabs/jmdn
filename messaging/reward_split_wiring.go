package messaging

// Activation of the buddy staking-reward split (fee_recipients.go,
// docs/STAKING-REWARDS-DESIGN.md) by block height: consensus.
// reward_split_from_height. The rule is per height, never a node-wide switch:
// every node that applies block N (sequencer build, live receive, catch-up
// sync) asks RewardSplitActive(N), so all of them apply the same rule to the
// same block whatever order they were restarted in, and blocks below the
// height are never re-checked against reward addresses bound later.
//
// Activation is not available yet (rewardSplitActivationAvailable): any
// non-zero height is refused at boot, so the split framework below is inert
// in production.

import (
	"fmt"

	"gossipnode/config/settings"
)

// rewardSplitActivationAvailable is false until the signer set the split
// pays is bound into consensus. Today the split pays the YES signers of block
// N-1's locally stored certificate, which no hash covers: a sync peer can make
// a node store another quorum-valid subset of the votes, and that node then
// derives a different split from the rest of the fleet and stops at the first
// split block. Until that binding exists no node may activate the split:
// ValidateRewardSplitConfig refuses any non-zero
// consensus.reward_split_from_height at boot, and the height every path reads
// (rewardSplitFromHeightFn) stays 0 whatever the configuration says.
const rewardSplitActivationAvailable = false

// configuredRewardSplitFromHeightFn reads consensus.reward_split_from_height
// (env JMDN_CONSENSUS_REWARD_SPLIT_FROM_HEIGHT) as configured; a seam for
// tests. Only the boot check reads it.
var configuredRewardSplitFromHeightFn = settings.RewardSplitFromHeight

// rewardSplitFromHeightFn is the split height every path uses (build,
// receive, sync): the configured height once activation is available, 0
// until then. A seam for tests (SetRewardSplitFromHeightForTest).
var rewardSplitFromHeightFn = func() uint64 {
	if !rewardSplitActivationAvailable {
		return 0
	}
	return configuredRewardSplitFromHeightFn()
}

// SetRewardSplitFromHeightForTest makes the reward split active from height
// from in other packages' tests and returns a function that restores the
// previous seam. 0 = off. Not for production use: no production code calls
// it.
func SetRewardSplitFromHeightForTest(from uint64) (restore func()) {
	prev := rewardSplitFromHeightFn
	rewardSplitFromHeightFn = func() uint64 { return from }
	return func() { rewardSplitFromHeightFn = prev }
}

// RewardSplitActive reports whether block height carries the reward split:
// the split height is set and height is at or above it. Below it (and always
// while it is 0, which in production is every height until activation is
// available) a block must carry no FeeRecipients.
func RewardSplitActive(height uint64) bool {
	from := rewardSplitFromHeightFn()
	return from > 0 && height >= from
}

// ValidateRewardSplitConfig is the boot check of
// consensus.reward_split_from_height. 0 (off, the default) passes. Any other
// value is refused while activation is not available
// (rewardSplitActivationAvailable): the paid signer set is not yet bound into
// consensus. Once it is, the height must also meet
// validateRewardSplitPreconditions.
func ValidateRewardSplitConfig() error {
	from := configuredRewardSplitFromHeightFn()
	if from == 0 {
		return nil
	}
	if !rewardSplitActivationAvailable {
		return fmt.Errorf("consensus.reward_split_from_height %d (env JMDN_CONSENSUS_REWARD_SPLIT_FROM_HEIGHT) cannot be set in this release: activation waits for the paid signer set to be bound into consensus (the split would pay the signers of the previous block's stored certificate, which no hash covers, so nodes holding different valid certificates would derive different splits); leave it at 0", from)
	}
	return validateRewardSplitPreconditions(from)
}

// validateRewardSplitPreconditions refuses a split height the split cannot
// run at safely. At the first split height H:
//
//   - block linkage is enforced (consensus.flags.enforce_block_linkage), so
//     the live receive path admits block N only on top of block N-1 and the
//     recompute reads N-1's stored certificate and the state after it;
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
//
// These are necessary, not sufficient: the paid signer set must also be
// bound into consensus (rewardSplitActivationAvailable), see
// docs/STAKING-REWARDS-DESIGN.md "Open before activation".
func validateRewardSplitPreconditions(from uint64) error {
	if !EnforceBlockLinkage {
		return fmt.Errorf("consensus.reward_split_from_height %d needs block linkage (consensus.flags.enforce_block_linkage / JMDN_ENFORCE_BLOCK_LINKAGE): the split is recomputed on top of block N-1", from)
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
