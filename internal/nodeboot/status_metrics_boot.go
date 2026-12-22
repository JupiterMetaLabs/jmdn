package nodeboot

import (
	"context"
	"errors"

	"gossipnode/DB_OPs"
	"gossipnode/messaging/BlockProcessing"
	"gossipnode/metrics"

	"github.com/JupiterMetaLabs/ion"
)

// Boot reads for SeedNodeStatusMetrics; seams for tests.
var (
	statusBootTipMarker   = DB_OPs.LatestBlockMarker
	statusBootAppliedTip  = func() (uint64, bool, error) { return DB_OPs.GetAppliedAnchor(nil) }
	statusBootHaltLoadErr = func() error { _, _, err := BlockProcessing.ApplyHaltStatus(); return err }
)

// SeedNodeStatusMetrics gives the node-status metrics their stored values once
// at boot, so a scrape before the first block reads the node's real state:
//
//   - jmdn_block_height from the stored tip: the latest_block marker and the
//     applied anchor, whichever is higher (two sync-KV reads, no SQL);
//   - jmdn_block_apply_halted and jmdn_block_apply_halt_known from the halt
//     record, by loading it now (BlockProcessing.ApplyHaltStatus) instead of
//     at the first block apply, which would otherwise leave a node halted
//     before this start reading halted 0 (with halt_known 0) until a block
//     arrives.
//
// Call once, after the ThebeDB handle is set. A failed read is logged (WARN)
// and leaves that metric to be set by the first block (halt_known stays 0, so
// a scraper sees the halt state as unknown); it changes nothing else.
func SeedNodeStatusMetrics(ctx context.Context) error {
	var errs []error
	tip, err := statusBootTipMarker()
	if err != nil {
		errs = append(errs, err)
	}
	if anchor, ok, aerr := statusBootAppliedTip(); aerr != nil {
		errs = append(errs, aerr)
	} else if ok && anchor > tip {
		tip = anchor
	}
	metrics.NoteBlockHeight(tip)
	if herr := statusBootHaltLoadErr(); herr != nil {
		errs = append(errs, herr)
	}
	err = errors.Join(errs...)
	if err != nil {
		if logger := mainLogger(); logger != nil {
			logger.Warn(ctx, "node-status metrics: a stored value could not be read at boot; jmdn_block_height / jmdn_block_apply_halted are set by the first block instead",
				ion.Err(err))
		}
	}
	return err
}
