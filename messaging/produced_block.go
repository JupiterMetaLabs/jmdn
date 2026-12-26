package messaging

// Finishing a block this node produced. The record it works from, and why it
// exists, is in DB_OPs/produced_block.go.

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"

	"gossipnode/DB_OPs"
	"gossipnode/config"
	"gossipnode/messaging/BlockProcessing"
	"gossipnode/pkg/diskguard"

	"github.com/JupiterMetaLabs/ion"
	"github.com/ethereum/go-ethereum/common"
)

// producedBlockRecord is the durable record of the block being produced; a seam
// for tests.
type producedBlockRecord struct {
	save      func(*config.ZKBlock) error
	recorded  func() (*DB_OPs.ProducedBlock, error)
	load      func() (*config.ZKBlock, error)
	inState   func(*config.ZKBlock) (bool, error)
	clear     func() error
	unapplied func(common.Hash) error
	latestTip func() (uint64, error)
}

var producedRecord = producedBlockRecord{
	save:      DB_OPs.SaveProducedBlock,
	recorded:  DB_OPs.RecordedProducedBlock,
	load:      DB_OPs.LoadProducedBlock,
	inState:   DB_OPs.ProducedBlockInState,
	clear:     DB_OPs.ClearProducedBlock,
	unapplied: DB_OPs.MarkProducedBlockUnapplied,
	latestTip: DB_OPs.GetLatestDataCompleteBlock,
}

// applyHaltReason reads the block-apply halt; a seam for tests.
var applyHaltReason = BlockProcessing.ApplyHaltReason

// recordProducedBlock saves block before it is applied. A record an earlier
// block left is settled first: a certified block is finished at boot, never
// here, so while one is still part of the state nothing else is applied.
func recordProducedBlock(block *config.ZKBlock) error {
	left, err := producedRecord.recorded()
	if err != nil {
		return fmt.Errorf("block %d not applied: %w", block.BlockNumber, err)
	}
	if left != nil {
		done, err := producedBlockSettled(left)
		if !done && err == nil && !left.RollingBack && left.Number == block.BlockNumber && left.Hash == block.BlockHash {
			return nil // the same transactions, proposed again: this completes them
		}
		if err != nil {
			return fmt.Errorf("block %d not applied: %w", block.BlockNumber, err)
		}
		if !done {
			return fmt.Errorf("block %d not applied: this node's state holds part of block %d (%s); restart the node to finish it", block.BlockNumber, left.Number, left.Hash.Hex())
		}
		if err := producedRecord.clear(); err != nil {
			return fmt.Errorf("block %d not applied: %w", block.BlockNumber, err)
		}
	}
	if err := producedRecord.save(block); err != nil {
		return fmt.Errorf("block %d not applied: %w", block.BlockNumber, err)
	}
	return nil
}

// producedBlockSettled reports whether nothing is left to do for the recorded
// block: its height is committed, or the state holds nothing of it.
func producedBlockSettled(rec *DB_OPs.ProducedBlock) (bool, error) {
	if last := unclearedProducedBlock.Load(); last != nil && *last == *rec {
		return true, nil
	}
	tip, err := producedRecord.latestTip()
	if err != nil {
		return false, err
	}
	if tip >= rec.Number || rec.Unapplied {
		return true, nil
	}
	if rec.RollingBack {
		return false, nil
	}
	block, err := producedRecord.load()
	if err != nil {
		return false, err
	}
	in, err := producedRecord.inState(block)
	return !in, err
}

// forgetProducedBlock ends the record of a block that is finished one way or the
// other: committed, or halted with the halt recorded. A failure to clear is not
// one: the next block in this process finds the block settled, and the next start
// finds its height committed or the node halted, and drops the record then. For a
// block the state holds nothing of, use forgetUnappliedBlock.
func forgetProducedBlock(ctx context.Context, block *config.ZKBlock) {
	if err := producedRecord.clear(); err != nil {
		if rec, rerr := producedRecord.recorded(); rerr == nil {
			unclearedProducedBlock.Store(rec)
		}
		broadcastLogger().Warn(ctx, "The record of a produced block could not be cleared; the next block or start clears it",
			ion.Uint64("block_number", block.BlockNumber), ion.Err(err))
	}
}

// forgetUnappliedBlock ends the record of a block the state holds nothing of (its
// rollback completed, or nothing of it was applied). Its record alone cannot tell
// that once a rollback has started, so when it cannot be cleared it is marked
// unapplied, and the next start drops it instead of halting. Only if that write
// fails too does a restart halt.
func forgetUnappliedBlock(ctx context.Context, block *config.ZKBlock) {
	err := producedRecord.clear()
	if err == nil {
		return
	}
	merr := producedRecord.unapplied(block.BlockHash)
	if rec, rerr := producedRecord.recorded(); rerr == nil {
		unclearedProducedBlock.Store(rec)
	}
	if merr == nil {
		broadcastLogger().Warn(ctx, "The record of a rolled-back produced block could not be cleared; it is marked so that the next block or start clears it",
			ion.Uint64("block_number", block.BlockNumber), ion.Err(err))
		return
	}
	broadcastLogger().Error(ctx, "The record of a rolled-back produced block could neither be cleared nor marked; the next block in this process clears it, but a restart before that halts block apply",
		fmt.Errorf("%w; mark: %w", err, merr), ion.Uint64("block_number", block.BlockNumber))
}

// unclearedProducedBlock is a finished block whose record could not be cleared.
// After a rollback the record alone cannot tell that the rollback completed.
var unclearedProducedBlock atomic.Pointer[DB_OPs.ProducedBlock]

// haltOnProducedBlock halts block apply because of a block this node produced.
// Once the halt itself survives a restart the record has served its purpose: the
// state is rebuilt, not finished.
func haltOnProducedBlock(ctx context.Context, block *config.ZKBlock, reason string) error {
	haltBlockApply(ctx, reason)
	if haltRecorded() {
		forgetProducedBlock(ctx, block)
	}
	return fmt.Errorf("%w: %s", BlockProcessing.ErrApplyHalted, reason)
}

// commitProducedTip advances the tip to a block that is applied and stored, then
// ends its record. While the tip could not be written the record stays, so a
// restart advances it.
func commitProducedTip(ctx context.Context, block *config.ZKBlock) {
	// W1: the sequencer's own committed anchor block fixes the next selection
	// period's pool on this node too (receivers record it in admitZKBlock).
	if aerr := RecordCommitteeAnchor(block); aerr != nil {
		broadcastLogger().Error(ctx, "committee anchor: could not record the pool defined by this anchor block", aerr,
			ion.Uint64("block_number", block.BlockNumber))
	}
	if _, _, err := DB_OPs.UpdateLatestBlockMonotonic(block.BlockNumber); err != nil {
		broadcastLogger().Warn(ctx, "latest_block monotonic update failed (non-fatal: the next data-complete tip read repairs it)",
			ion.String("error", err.Error()),
			ion.Uint64("block_number", block.BlockNumber))
		return
	}
	forgetProducedBlock(ctx, block)
}

// ResumeProducedBlock finishes the certified block this node was applying as its
// producer when it last stopped, if its state holds part of that block. No other
// node has the block, so nothing would deliver it again: it is applied and stored
// here, and peers get it by catch-up. If it cannot be finished, block apply halts,
// and this node proposes nothing on top of it. A block the state holds nothing of
// is dropped, and its height is proposed again: storing it would give this node a
// block no other node has, while another block may have been certified at that
// height since (a node that took over as sequencer).
//
// Call it at boot after RecoverPendingTxApply and the contract executor's
// registration, before anything can apply or propose a block. An error means the
// record could not be read or acted on: the node must not start.
func ResumeProducedBlock(ctx context.Context) error {
	rec, err := producedRecord.recorded()
	if err != nil {
		return err
	}
	if rec == nil {
		return nil
	}
	if reason, herr := applyHaltReason(); herr != nil {
		return herr
	} else if reason != "" {
		return nil // halted: the state is rebuilt, not finished
	}
	tip, err := producedRecord.latestTip()
	if err != nil {
		return err
	}
	if tip >= rec.Number { // stopped after the block was committed
		return producedRecord.clear()
	}
	if rec.Unapplied { // its rollback completed
		return producedRecord.clear()
	}
	block, err := producedRecord.load()
	if err != nil {
		return err
	}
	if rec.RollingBack {
		return ignoreHalt(haltOnProducedBlock(ctx, block, fmt.Sprintf(
			"producer: this node stopped while it was rolling back block %d (%s); what its state holds of the block is unknown", block.BlockNumber, block.BlockHash.Hex())))
	}
	partly, err := producedRecord.inState(block)
	if err != nil {
		return err
	}
	if !partly {
		broadcastLogger().Info(ctx, "This node stopped before applying the certified block it produced; dropping it, the height is proposed again",
			ion.Uint64("block_number", block.BlockNumber),
			ion.String("block_hash", block.BlockHash.Hex()))
		return producedRecord.clear()
	}
	if tip+1 != block.BlockNumber {
		return ignoreHalt(haltOnProducedBlock(ctx, block, fmt.Sprintf(
			"producer: block %d (%s) is partly applied but the stored chain ends at block %d", block.BlockNumber, block.BlockHash.Hex(), tip)))
	}

	broadcastLogger().Warn(ctx, "This node stopped while it was applying a certified block it produced; finishing the same block",
		ion.Uint64("block_number", block.BlockNumber),
		ion.String("block_hash", block.BlockHash.Hex()))
	// Refusing to complete it would end in a halt (see applyProducedBlock).
	ctx = diskguard.WithBypass(ctx)
	if err := finishProducedBlock(ctx, block); err != nil {
		if errors.Is(err, BlockProcessing.ErrApplyHalted) {
			return nil
		}
		// Rolled back completely, as a failure while running would be: the
		// height is proposed again.
		broadcastLogger().Error(ctx, "The certified block this node was applying failed and was rolled back; the height will be proposed again", err,
			ion.Uint64("block_number", block.BlockNumber),
			ion.String("block_hash", block.BlockHash.Hex()))
		return nil
	}
	commitProducedTip(ctx, block)
	broadcastLogger().Info(ctx, "Finished the block this node was applying when it stopped",
		ion.Uint64("block_number", block.BlockNumber),
		ion.String("block_hash", block.BlockHash.Hex()))
	return nil
}

// ignoreHalt drops the error of a halt: the node starts, halted, so an operator
// can read the reason from its status endpoint.
func ignoreHalt(err error) error {
	if errors.Is(err, BlockProcessing.ErrApplyHalted) {
		return nil
	}
	return err
}
