package messaging

// W2 growing committee: committee members learn the size of a round's
// committee through this hook (MessagePassing cannot import messaging).

import (
	MessagePassing "gossipnode/AVC/BuddyNodes/MessagePassing"
	"gossipnode/config"
)

func init() {
	MessagePassing.SetCommitteeSizeForBlock(memberCommitteeSize)
}

// memberCommitteeSize is k(p) for block's round while the growing committee
// applies there, and 0 otherwise, so members keep config.MaxMainPeers below
// the activation height exactly as before.
func memberCommitteeSize(block *config.ZKBlock) (int, error) {
	if block == nil || !CommitteeV2Enabled || !CommitteeGrowthActive(block.BlockNumber) {
		return 0, nil
	}
	return CommitteeSizeForBlock(block)
}
