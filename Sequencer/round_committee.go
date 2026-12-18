package Sequencer

// Round committee size. Under committee v2 a round seats the committee its
// draw returns (messaging.CommitteeSizeForBlock): min(N, max_validators), or
// k(p) once consensus.committee_growth_from_height is reached. So the
// sequencer recruits, subscribes and asks that many, and the round's
// formation quorum is ceil(2k/3) - for any max_validators, not only 7 (the
// paper's committee-size sweep). Without committee v2 every round keeps
// config.MaxMainPeers. The sequencer runs one round at a time; Start sets the
// size for its round.

import (
	"sync/atomic"

	"gossipnode/config"
	"gossipnode/messaging"
	"gossipnode/metrics"
)

var (
	roundCommitteeSize atomic.Int64 // 0: not set (config.MaxMainPeers)
	roundGrowth        atomic.Bool  // the round's size comes from its committee draw
)

// committeeSize is the number of committee members of the current round.
func committeeSize() int {
	if n := roundCommitteeSize.Load(); n > 0 {
		return int(n)
	}
	return config.MaxMainPeers
}

// setRoundCommitteeSize records the committee size of block's round. Without
// committee v2, or when the size cannot be derived, the round keeps
// config.MaxMainPeers (today's behaviour).
func setRoundCommitteeSize(block *config.ZKBlock) {
	roundCommitteeSize.Store(0)
	roundGrowth.Store(false)
	defer func() { metrics.CommitteeSeats.Set(float64(committeeSize())) }()
	if block == nil || !messaging.CommitteeV2Enabled {
		return
	}
	n, err := committeeSizeForBlock(block)
	if err != nil || n <= 0 {
		return
	}
	roundCommitteeSize.Store(int64(n))
	roundGrowth.Store(true)
}

// committeeSizeForBlock is messaging.CommitteeSizeForBlock; a seam for tests.
var committeeSizeForBlock = messaging.CommitteeSizeForBlock
