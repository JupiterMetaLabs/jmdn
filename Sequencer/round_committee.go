package Sequencer

// Round committee size (W2 growing committee). Below
// consensus.committee_growth_from_height every round seats config.MaxMainPeers
// members. From it, the committee of period p has k(p) members
// (messaging.CommitteeSizeForBlock), so the sequencer recruits, subscribes
// and asks that many, and the round's formation quorum is ceil(2k/3). The
// sequencer runs one round at a time; Start sets the size for its round.

import (
	"sync/atomic"

	"gossipnode/config"
	"gossipnode/messaging"
	"gossipnode/metrics"
)

var (
	roundCommitteeSize atomic.Int64 // 0: not set (config.MaxMainPeers)
	roundGrowth        atomic.Bool  // the growing committee applies this round
)

// committeeSize is the number of committee members of the current round.
func committeeSize() int {
	if n := roundCommitteeSize.Load(); n > 0 {
		return int(n)
	}
	return config.MaxMainPeers
}

// setRoundCommitteeSize records the committee size of block's round. Below the
// growth activation height, or when the size cannot be derived, the round
// keeps config.MaxMainPeers (today's behaviour).
func setRoundCommitteeSize(block *config.ZKBlock) {
	roundCommitteeSize.Store(0)
	roundGrowth.Store(false)
	defer func() { metrics.CommitteeSeats.Set(float64(committeeSize())) }()
	if block == nil || !messaging.CommitteeV2Enabled || !growthActive(block.BlockNumber) {
		return
	}
	n, err := committeeSizeForBlock(block)
	if err != nil || n <= 0 {
		return
	}
	roundCommitteeSize.Store(int64(n))
	roundGrowth.Store(true)
}

// committeeSizeForBlock and growthActive are the messaging functions; seams
// for tests.
var (
	committeeSizeForBlock = messaging.CommitteeSizeForBlock
	growthActive          = messaging.CommitteeGrowthActive
)
