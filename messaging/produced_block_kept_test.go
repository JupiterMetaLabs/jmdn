package messaging

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"gossipnode/DB_OPs"
	"gossipnode/config"
	"gossipnode/messaging/BlockProcessing"
	"gossipnode/pkg/diskguard"

	"github.com/ethereum/go-ethereum/common"
)

// producedBlockHarness replaces the apply+store call and the halt with fakes.
// results[i] is what apply attempt i returns; past the end, the last repeats.
type producedBlockHarness struct {
	calls   int
	results []error
	halted  []string

	// The block record, held in memory.
	record  *DB_OPs.ProducedBlock
	block   *config.ZKBlock
	inState bool
	tip     uint64
	recErr  error // returned by save and clear
	markErr error // returned by marking the record unapplied
	haltRec string
}

func installProducedBlockHarness(t *testing.T, results ...error) *producedBlockHarness {
	t.Helper()
	h := &producedBlockHarness{results: results}
	prevApply, prevHalt := applyAndStoreBlock, haltBlockApply
	prevAttempts, prevDelay := keptBlockAttempts, keptBlockRetryDelay
	prevRecord, prevRecorded, prevHaltReason := producedRecord, haltRecorded, applyHaltReason
	applyHaltReason = func() (string, error) { return h.haltRec, nil }
	haltRecorded = func() bool { return len(h.halted) > 0 }
	producedRecord = producedBlockRecord{
		save: func(b *config.ZKBlock) error {
			if h.recErr == nil {
				h.record, h.block = &DB_OPs.ProducedBlock{Number: b.BlockNumber, Hash: b.BlockHash}, b
			}
			return h.recErr
		},
		recorded: func() (*DB_OPs.ProducedBlock, error) { return h.record, nil },
		load:     func() (*config.ZKBlock, error) { return h.block, nil },
		inState:  func(*config.ZKBlock) (bool, error) { return h.inState, nil },
		clear: func() error {
			if h.recErr == nil {
				h.record = nil
			}
			return h.recErr
		},
		unapplied: func(hash common.Hash) error {
			if h.markErr == nil && h.record != nil && h.record.Hash == hash {
				h.record.Unapplied = true
			}
			return h.markErr
		},
		latestTip: func() (uint64, error) { return h.tip, nil },
	}
	applyAndStoreBlock = func(context.Context, *config.ZKBlock) error {
		i := h.calls
		h.calls++
		if i >= len(h.results) {
			i = len(h.results) - 1
		}
		return h.results[i]
	}
	haltBlockApply = func(_ context.Context, reason string) { h.halted = append(h.halted, reason) }
	keptBlockAttempts, keptBlockRetryDelay = 3, time.Millisecond
	t.Cleanup(func() {
		applyAndStoreBlock, haltBlockApply = prevApply, prevHalt
		producedRecord, haltRecorded, applyHaltReason = prevRecord, prevRecorded, prevHaltReason
		unclearedProducedBlock.Store(nil)
		keptBlockAttempts, keptBlockRetryDelay = prevAttempts, prevDelay
	})
	return h
}

func keptErr() error {
	return fmt.Errorf("block 3: store failed after contract-state commit: %w: %w",
		BlockProcessing.ErrBlockKeptApplied, errors.New("connection reset"))
}

func producedBlock() *config.ZKBlock {
	return &config.ZKBlock{BlockNumber: 3, BlockHash: common.HexToHash("0x03")}
}

// A store that fails once: the producer applies the same certified block
// again, which completes it, and does not halt.
func TestApplyProducedBlock_KeptBlockCompletedOnRetry(t *testing.T) {
	h := installProducedBlockHarness(t, keptErr(), nil)
	if err := applyProducedBlock(context.Background(), producedBlock()); err != nil {
		t.Fatalf("applyProducedBlock: %v", err)
	}
	if h.calls != 2 {
		t.Fatalf("apply called %d times, want 2", h.calls)
	}
	if len(h.halted) != 0 {
		t.Fatalf("halted: %v", h.halted)
	}
}

// A store that keeps failing: the producer halts block apply, so the next
// round is not built on a block no peer has.
func TestApplyProducedBlock_KeptBlockHaltsWhenItCannotComplete(t *testing.T) {
	h := installProducedBlockHarness(t, keptErr())
	err := applyProducedBlock(context.Background(), producedBlock())
	if !errors.Is(err, BlockProcessing.ErrApplyHalted) {
		t.Fatalf("err = %v, want ErrApplyHalted", err)
	}
	if h.calls != 1+keptBlockAttempts {
		t.Fatalf("apply called %d times, want %d", h.calls, 1+keptBlockAttempts)
	}
	if len(h.halted) != 1 || !strings.Contains(h.halted[0], "block 3") {
		t.Fatalf("halt reasons = %v", h.halted)
	}
}

// After the first attempt kept the block, a later failure of any kind (the
// marked transactions are skipped, so it is no longer ErrBlockKeptApplied)
// still halts.
func TestApplyProducedBlock_KeptBlockThenOtherErrorHalts(t *testing.T) {
	h := installProducedBlockHarness(t, keptErr(), errors.New("block 3: store failed after apply, rolled back"))
	err := applyProducedBlock(context.Background(), producedBlock())
	if !errors.Is(err, BlockProcessing.ErrApplyHalted) || len(h.halted) != 1 {
		t.Fatalf("err = %v, halts = %v; want one halt", err, h.halted)
	}
}

// A contract transaction recorded but not fully written is going to be applied,
// so no peer may be left without the block: the producer applies it again, which
// completes the transaction from its record.
func TestApplyProducedBlock_PendingContractTxCompletedOnRetry(t *testing.T) {
	pending := fmt.Errorf("block processing failed at transaction 1/1: %w", DB_OPs.ErrContractApplyPending)
	h := installProducedBlockHarness(t, pending, nil)
	if err := applyProducedBlock(context.Background(), producedBlock()); err != nil {
		t.Fatalf("applyProducedBlock: %v", err)
	}
	if h.calls != 2 || len(h.halted) != 0 {
		t.Fatalf("calls=%d halts=%v; want 2 calls, no halt", h.calls, h.halted)
	}
	h = installProducedBlockHarness(t, pending)
	if err := applyProducedBlock(context.Background(), producedBlock()); !errors.Is(err, BlockProcessing.ErrApplyHalted) || len(h.halted) != 1 {
		t.Fatalf("err = %v, halts = %v; want one halt when it cannot complete", err, h.halted)
	}
	if !strings.Contains(h.halted[0], "recorded contract transaction") || strings.Contains(h.halted[0], "could not be stored") {
		t.Fatalf("the halt reason must name the pending transaction: %s", h.halted[0])
	}
}

// Any other failure is returned as before: the block was rolled back, nothing
// is retried and nothing halts.
func TestApplyProducedBlock_OtherErrorsUnchanged(t *testing.T) {
	plain := errors.New("block 3: store failed after apply, rolled back (fail closed)")
	h := installProducedBlockHarness(t, plain)
	if err := applyProducedBlock(context.Background(), producedBlock()); !errors.Is(err, plain) {
		t.Fatalf("err = %v, want the apply error", err)
	}
	if h.calls != 1 || len(h.halted) != 0 {
		t.Fatalf("calls=%d halts=%v; want 1 call, no halt", h.calls, h.halted)
	}
	h2 := installProducedBlockHarness(t, nil)
	if err := applyProducedBlock(context.Background(), producedBlock()); err != nil || h2.calls != 1 {
		t.Fatalf("success path: err=%v calls=%d", err, h2.calls)
	}
}

// Completing a block the producer has already applied bypasses the disk
// guard (refusing it would end in a halt); the first attempt does not.
func TestApplyProducedBlock_RetriesBypassDiskGuard(t *testing.T) {
	h := installProducedBlockHarness(t, keptErr(), nil)
	var bypassed []bool
	inner := applyAndStoreBlock
	applyAndStoreBlock = func(ctx context.Context, b *config.ZKBlock) error {
		bypassed = append(bypassed, diskguard.Bypassed(ctx))
		return inner(ctx, b)
	}
	if err := applyProducedBlock(context.Background(), producedBlock()); err != nil {
		t.Fatalf("applyProducedBlock: %v", err)
	}
	if h.calls != 2 || len(bypassed) != 2 || bypassed[0] || !bypassed[1] {
		t.Fatalf("calls %d, bypassed %v; want first attempt guarded, retry bypassed", h.calls, bypassed)
	}
}

// A failure that leaves part of the block in the state (its rollback did not run)
// is completed or halted like a kept block: the producer must not go on proposing.
func TestApplyProducedBlock_PartLeftInStateIsCompletedOrHalts(t *testing.T) {
	plain := errors.New("block 3: marker revocation failed, prefix left applied")
	h := installProducedBlockHarness(t, plain, nil)
	h.inState = true
	if err := applyProducedBlock(context.Background(), producedBlock()); err != nil || h.calls != 2 || len(h.halted) != 0 {
		t.Fatalf("err=%v calls=%d halts=%v; want it completed on the second attempt", err, h.calls, h.halted)
	}
	h = installProducedBlockHarness(t, plain)
	h.inState = true
	err := applyProducedBlock(context.Background(), producedBlock())
	if !errors.Is(err, BlockProcessing.ErrApplyHalted) || len(h.halted) != 1 {
		t.Fatalf("err=%v halts=%v; want one halt", err, h.halted)
	}
	if h.record != nil {
		t.Fatal("the record outlived a recorded halt: after a repair the block would be applied again")
	}
}

// The record exists while the block is applied, and not after a rolled-back
// failure. A block that cannot be recorded is not applied at all.
func TestApplyProducedBlock_RecordsTheBlockFirst(t *testing.T) {
	plain := errors.New("rolled back")
	h := installProducedBlockHarness(t, plain)
	inner := applyAndStoreBlock
	applyAndStoreBlock = func(ctx context.Context, b *config.ZKBlock) error {
		if h.record == nil || h.record.Hash != b.BlockHash {
			t.Error("applied without a record of the block")
		}
		return inner(ctx, b)
	}
	if err := applyProducedBlock(context.Background(), producedBlock()); !errors.Is(err, plain) || h.record != nil {
		t.Fatalf("err=%v record=%v; want the apply error and no record", err, h.record)
	}
	h.recErr = errors.New("disk full")
	h.calls = 0
	if err := applyProducedBlock(context.Background(), producedBlock()); !errors.Is(err, h.recErr) || h.calls != 0 {
		t.Fatalf("err=%v calls=%d; want the write error and nothing applied", err, h.calls)
	}
}

// A record an earlier block left decides whether the next one may be applied.
func TestApplyProducedBlock_EarlierRecord(t *testing.T) {
	earlier := DB_OPs.ProducedBlock{Number: 3, Hash: common.HexToHash("0xee")}
	rolling := earlier
	rolling.RollingBack = true
	same := DB_OPs.ProducedBlock{Number: 3, Hash: producedBlock().BlockHash}
	for name, tc := range map[string]struct {
		rec     DB_OPs.ProducedBlock
		inState bool
		tip     uint64
		applied bool
	}{
		"nothing of it in the state":      {earlier, false, 2, true},
		"part of it in the state":         {earlier, true, 2, false},
		"its height is committed":         {earlier, true, 3, true},
		"stopped while rolling back":      {rolling, false, 2, false},
		"the same block, partly in state": {same, true, 2, true},
	} {
		t.Run(name, func(t *testing.T) {
			h := installProducedBlockHarness(t, nil)
			rec := tc.rec
			h.record, h.block, h.inState, h.tip = &rec, &config.ZKBlock{}, tc.inState, tc.tip
			err := applyProducedBlock(context.Background(), producedBlock())
			if (h.calls == 1) != tc.applied || (err == nil) != tc.applied {
				t.Fatalf("calls=%d err=%v; want applied=%v", h.calls, err, tc.applied)
			}
		})
	}
}

// A completed rollback whose record could not be cleared does not block the
// producer: the same process knows the block is settled.
func TestApplyProducedBlock_ClearFailsAfterRollback(t *testing.T) {
	h := installProducedBlockHarness(t, errors.New("rolled back"), nil)
	inner := applyAndStoreBlock
	applyAndStoreBlock = func(ctx context.Context, b *config.ZKBlock) error {
		if h.calls == 0 {
			h.record.RollingBack = true
			h.recErr = errors.New("write failed")
		}
		return inner(ctx, b)
	}
	if err := applyProducedBlock(context.Background(), producedBlock()); err == nil || h.record == nil {
		t.Fatalf("premise: err=%v record=%v", err, h.record)
	}
	h.recErr = nil
	next := &config.ZKBlock{BlockNumber: 3, BlockHash: common.HexToHash("0x33")}
	if err := applyProducedBlock(context.Background(), next); err != nil {
		t.Fatalf("the next block: %v", err)
	}
}

// restart forgets what the process knew, as a restart does.
func (h *producedBlockHarness) restart() {
	unclearedProducedBlock.Store(nil)
	h.calls, h.halted = 0, nil
}

// A rollback completed but its record could not be cleared: the record is marked
// unapplied, and the next start drops it instead of halting a node whose state
// is fine.
func TestResumeProducedBlock_RollbackCompletedButNotCleared(t *testing.T) {
	h := installProducedBlockHarness(t, errors.New("rolled back"))
	h.tip = 2
	inner := applyAndStoreBlock
	applyAndStoreBlock = func(ctx context.Context, b *config.ZKBlock) error {
		h.record.RollingBack = true
		h.recErr = errors.New("write failed") // the clear after the rollback fails
		return inner(ctx, b)
	}
	if err := applyProducedBlock(context.Background(), producedBlock()); err == nil || h.record == nil || !h.record.Unapplied {
		t.Fatalf("err=%v record=%+v; want the error and the record marked unapplied", err, h.record)
	}
	h.recErr = nil
	h.restart()
	if err := ResumeProducedBlock(context.Background()); err != nil || len(h.halted) != 0 || h.record != nil || h.calls != 0 {
		t.Fatalf("err=%v halts=%v record=%+v calls=%d; want the record dropped, no halt, nothing applied", err, h.halted, h.record, h.calls)
	}
}

// If the record can be neither cleared nor marked, a restart still halts: the
// record alone cannot tell a completed rollback from one that stopped part-way.
func TestResumeProducedBlock_RollbackNotMarkedStillHalts(t *testing.T) {
	h := installProducedBlockHarness(t, errors.New("rolled back"))
	h.tip = 2
	inner := applyAndStoreBlock
	applyAndStoreBlock = func(ctx context.Context, b *config.ZKBlock) error {
		h.record.RollingBack = true
		h.recErr, h.markErr = errors.New("write failed"), errors.New("write failed")
		return inner(ctx, b)
	}
	_ = applyProducedBlock(context.Background(), producedBlock())
	h.recErr, h.markErr = nil, nil
	h.restart()
	if err := ResumeProducedBlock(context.Background()); err != nil || len(h.halted) != 1 {
		t.Fatalf("err=%v halts=%v; want one halt", err, h.halted)
	}
}

// A recorded block the state holds nothing of is dropped at start, not stored:
// another block may have been certified at that height since. One the state
// holds part of is finished.
func TestResumeProducedBlock_NothingAppliedIsDropped(t *testing.T) {
	for _, partly := range []bool{false, true} {
		h := installProducedBlockHarness(t, nil)
		h.tip = 2
		if err := recordProducedBlock(producedBlock()); err != nil {
			t.Fatal(err)
		}
		h.inState = partly
		h.restart()
		if err := ResumeProducedBlock(context.Background()); err != nil || len(h.halted) != 0 {
			t.Fatalf("partly=%v: err=%v halts=%v", partly, err, h.halted)
		}
		// When finished, the record stays until the tip is written, which this
		// harness has no store for.
		if want := map[bool]int{false: 0, true: 1}[partly]; h.calls != want || (!partly && h.record != nil) {
			t.Fatalf("partly=%v: applied %d times, record %+v; want %d (and no record when nothing was applied)", partly, h.calls, h.record, want)
		}
	}
}
