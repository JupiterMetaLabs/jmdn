//go:build applygate

package DB_OPs

import "gossipnode/config"

// ReconLoadedBlockForTest runs reconciliation on a block without storing it
// first. For applygate tests only.
func ReconLoadedBlockForTest(blk *config.ZKBlock) (bool, error) {
	return applyLoadedBlockRecon(nil, blk)
}
