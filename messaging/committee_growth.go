package messaging

// W2 growing committee: committee members learn the size of a round's
// committee through this hook (MessagePassing cannot import messaging).

import (
	"fmt"

	MessagePassing "gossipnode/AVC/BuddyNodes/MessagePassing"
	"gossipnode/config"
)

func init() {
	MessagePassing.SetCommitteeSizeForBlock(memberCommitteeSize)
	MessagePassing.SetCommitteeMembersForBlock(memberCommitteeIDs)
}

// memberCommitteeIDs is the seated committee of block's round under committee
// v2 (SelectCommittee). Without committee v2 there is no deterministic
// selection to check against, so it returns an error and the quorum early
// exit stays off (fail closed).
func memberCommitteeIDs(block *config.ZKBlock) ([]string, error) {
	if block == nil {
		return nil, fmt.Errorf("committee members: nil block")
	}
	if !CommitteeV2Enabled {
		return nil, fmt.Errorf("committee members: committee v2 off")
	}
	seated, err := SelectCommittee(RoundContextForBlock(block))
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(seated))
	for _, m := range seated {
		ids = append(ids, m.PeerID)
	}
	return ids, nil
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
