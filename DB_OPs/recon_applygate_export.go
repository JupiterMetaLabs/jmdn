//go:build applygate

package DB_OPs

import (
	"sync"

	"gossipnode/config"
)

// ReconLoadedBlockForTest runs reconciliation on a block without storing it
// first. For applygate tests only.
func ReconLoadedBlockForTest(blk *config.ZKBlock) (bool, error) {
	return applyLoadedBlockRecon(nil, blk)
}

// ResetStateApplyLockForTest gives the state-apply lock back after a simulated
// crash stopped its holder: a restarted process starts with a free lock. For
// applygate tests only.
func ResetStateApplyLockForTest() { stateApplyMu = sync.Mutex{} }
