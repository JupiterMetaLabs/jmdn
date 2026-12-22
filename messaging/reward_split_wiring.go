package messaging

// Activation of the buddy staking-reward split (fee_recipients.go,
// docs/STAKING-REWARDS-DESIGN.md) by block height: consensus.
// reward_split_from_height. The rule is per height, never a node-wide switch:
// every node that applies block N (sequencer build, live receive, catch-up
// sync) asks RewardSplitActive(N), so all of them apply the same rule to the
// same block whatever order they were restarted in, and blocks below the
// height are never re-checked against reward addresses bound later.

import (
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
