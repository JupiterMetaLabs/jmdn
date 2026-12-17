package BlockProcessing

// State fingerprint v2 (LtHash) in shadow mode ("consensus under 5 s" design
// doc-W5; consensus.state_fingerprint_v2_shadow). Logged next to v1 after
// every applied block; nothing here changes what the block carries or how it
// is checked.

import (
	"context"

	"gossipnode/DB_OPs"
	"gossipnode/config"

	"github.com/JupiterMetaLabs/ion"
)

func logShadowFingerprintV2(ctx context.Context, block *config.ZKBlock, v1 string) {
	v2, st, err := DB_OPs.ComputeStateFingerprintV2(ctx)
	if err != nil {
		logger().Warn(ctx, "State fingerprint v2 (shadow): not computed for this block",
			ion.Err(err),
			ion.Int64("block_number", int64(block.BlockNumber)),
			ion.String("function", "BlockProcessing.logShadowFingerprintV2"))
		return
	}
	logger().Info(ctx, "State fingerprint v2 (shadow)",
		ion.Int64("block_number", int64(block.BlockNumber)),
		ion.String("block_hash", block.BlockHash.Hex()),
		ion.String("fingerprint_v1", v1),
		ion.String("fingerprint_v2", v2.Hex()),
		ion.Int("accounts_touched", st.Touched),
		ion.Bool("full_recompute", st.Full),
		ion.String("full_recompute_reason", st.Reason),
		ion.Int64("v2_accounts_ms", st.Duration.Milliseconds()),
		ion.Bool("contracts_full_recompute", st.ContractsFull),
		ion.String("contracts_full_recompute_reason", st.ContractsReason),
		ion.String("function", "BlockProcessing.logShadowFingerprintV2"))
}
