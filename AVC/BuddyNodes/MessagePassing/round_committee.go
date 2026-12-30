package MessagePassing

// Round committee size on a committee member (W2 growing committee). Below
// the growth activation height a round's committee is config.MaxMainPeers;
// from it, the committee of the block's period has k(p) members, and a member
// syncs with, and populates its buddy list from, that many. The size comes
// from messaging (which imports this package), through a hook it installs.

import (
	"strings"

	"gossipnode/config"
	AVCStruct "gossipnode/config/PubSubMessages"
)

// committeeSizeForBlockFn returns k(p) for block's round while the growing
// committee is active, and 0 otherwise (keep config.MaxMainPeers).
var committeeSizeForBlockFn func(*config.ZKBlock) (int, error)

// SetCommitteeSizeForBlock installs the hook (messaging, at init).
func SetCommitteeSizeForBlock(fn func(*config.ZKBlock) (int, error)) {
	committeeSizeForBlockFn = fn
}

// roundCommitteeSizeFor is the committee size of the round of blockHash:
// k(p) when the growing committee applies, config.MaxMainPeers otherwise or
// when the block is not known here.
func roundCommitteeSizeFor(blockHash string) int {
	if fn := committeeSizeForBlockFn; fn != nil && blockHash != "" {
		if cm := AVCStruct.LookupConsensusMessageByBlockHash(blockHash); cm != nil && cm.ZKBlock != nil {
			if n, err := fn(cm.ZKBlock); err == nil && n > 0 {
				return n
			}
		}
	}
	return config.MaxMainPeers
}

// committeeMembersForBlockFn returns the peer IDs seated for block's round,
// from messaging.SelectCommittee(RoundContextForBlock(block)): the single
// committee source the vote path, the tally and certificate checks use.
// Installed by messaging at init (MessagePassing cannot import messaging).
var committeeMembersForBlockFn func(*config.ZKBlock) ([]string, error)

// SetCommitteeMembersForBlock installs the hook (messaging, at init).
func SetCommitteeMembersForBlock(fn func(*config.ZKBlock) ([]string, error)) {
	committeeMembersForBlockFn = fn
}

// roundCtx is one round's identity as a committee member sees it: the block,
// its consensus hash (binds period, committee and fee recipients), its
// period, and the identities seated by SelectCommittee for that round.
type roundCtx struct {
	Height        uint64
	BlockHash     string
	ConsensusHash string
	Period        uint64
	Members       map[string]bool
}

// size is K, the drawn committee size.
func (c roundCtx) size() int { return len(c.Members) }

// sameRound reports whether two contexts are the same round.
func (c roundCtx) sameRound(o roundCtx) bool {
	return c.Height == o.Height && strings.EqualFold(c.BlockHash, o.BlockHash) &&
		c.ConsensusHash == o.ConsensusHash && c.Period == o.Period
}

// resolveRoundCtx builds the round context of blockHash at height from the
// block's current proposal. ok is false when any part is unknown: block not
// known here, height mismatch, no consensus hash, no committee hook, a
// selection error or an empty committee. Callers then keep today's window.
func resolveRoundCtx(blockHash string, height uint64) (roundCtx, bool) {
	cm := AVCStruct.LookupConsensusMessageByBlockHash(blockHash)
	if cm == nil || cm.ZKBlock == nil || cm.ZKBlock.BlockNumber != height {
		return roundCtx{}, false
	}
	ch := cm.ZKBlock.ConsensusHashHex()
	fn := committeeMembersForBlockFn
	if ch == "" || fn == nil {
		return roundCtx{}, false
	}
	ids, err := fn(cm.ZKBlock)
	if err != nil || len(ids) == 0 {
		return roundCtx{}, false
	}
	members := make(map[string]bool, len(ids))
	for _, id := range ids {
		if id != "" {
			members[id] = true
		}
	}
	if len(members) == 0 {
		return roundCtx{}, false
	}
	return roundCtx{Height: height, BlockHash: blockHash, ConsensusHash: ch, Period: cm.ZKBlock.Period, Members: members}, true
}

// currentProposal is the consensus hash and period of the block's CURRENT
// cached proposal (a cheap cache read, no committee selection), and whether
// the block is known here at height.
func currentProposal(blockHash string, height uint64) (consensusHash string, period uint64, ok bool) {
	cm := AVCStruct.LookupConsensusMessageByBlockHash(blockHash)
	if cm == nil || cm.ZKBlock == nil || cm.ZKBlock.BlockNumber != height {
		return "", 0, false
	}
	return cm.ZKBlock.ConsensusHashHex(), cm.ZKBlock.Period, true
}

// pinnedConsensusHash is the consensus hash of the window's pinned round, or
// "" while there is no pin or the round has changed since (no quorum exit).
func pinnedConsensusHash(round func() (roundCtx, bool)) string {
	if round == nil {
		return ""
	}
	if rc, ok := round(); ok {
		return rc.ConsensusHash
	}
	return ""
}
