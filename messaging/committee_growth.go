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

// memberCommitteeSize is the committee size of block's round under committee
// v2 (min(N, max_validators), or k(p) with the growing committee), and 0
// without committee v2, so members then keep config.MaxMainPeers.
func memberCommitteeSize(block *config.ZKBlock) (int, error) {
	if block == nil || !CommitteeV2Enabled {
		return 0, nil
	}
	return CommitteeSizeForBlock(block)
}
