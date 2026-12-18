package MessagePassing

// Round committee size on a committee member (W2 growing committee). Below
// the growth activation height a round's committee is config.MaxMainPeers;
// from it, the committee of the block's period has k(p) members, and a member
// syncs with, and populates its buddy list from, that many. The size comes
// from messaging (which imports this package), through a hook it installs.

import (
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
