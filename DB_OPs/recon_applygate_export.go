//go:build applygate

package DB_OPs

import (
	"fmt"
	"sync"

	"gossipnode/config"
)

// ReconLoadedBlockForTest runs reconciliation on a block without storing it
// first. For applygate tests only.
func ReconLoadedBlockForTest(blk *config.ZKBlock) (bool, error) {
	return applyLoadedBlockRecon(nil, blk)
}

// SaveContractRecordForTest leaves a contract transaction recorded but not
// written, as a failed write of another block's apply does. For applygate tests
// only.
func SaveContractRecordForTest(a *ContractTxApply) error {
	h, err := getHandle(nil)
	if err != nil {
		return err
	}
	if saved, err := saveContractRecord(h, a); err != nil || !saved {
		return fmt.Errorf("save contract record: saved=%v: %w", saved, err)
	}
	return nil
}

// ResetStateApplyLockForTest gives the state-apply lock back after a simulated
// crash stopped its holder: a restarted process starts with a free lock. For
// applygate tests only.
func ResetStateApplyLockForTest() { stateApplyMu = sync.Mutex{} }
