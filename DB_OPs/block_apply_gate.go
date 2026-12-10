package DB_OPs

import (
	"sync"
	"time"
)

// blockApplyGate spans one WHOLE block apply (BlockProcessing's
// processBlockTransactions): every transaction, the rollback, the
// post-apply checks and any apply-halt record written on the way. Block
// applies hold it shared (EnterBlockApply / ExitBlockApply), so they run
// concurrently with each other exactly as before. CloseThebeDBGated takes it
// exclusively, so ThebeDB is never closed in the middle of a block apply, and
// no block apply can start after the close.
//
// The state-apply lock (LockStateApply) is held per commit, not per block,
// and several halt paths (contract-state halts, abandoned rollbacks) run
// outside it; this gate covers them.
//
// Lock order: blockApplyGate, then the state-apply lock. Block apply takes
// them in that order, and so does CloseThebeDBGated.
var blockApplyGate sync.RWMutex

// EnterBlockApply marks the start of a block apply. Pair with ExitBlockApply.
// Once shutdown has asked for the gate (CloseThebeDBGated) it blocks until
// the process exits, so no apply starts against a closing database.
func EnterBlockApply() { blockApplyGate.RLock() }

// ExitBlockApply marks the end of a block apply.
func ExitBlockApply() { blockApplyGate.RUnlock() }

var (
	// gateRequest starts the one exclusive acquisition of blockApplyGate made
	// at shutdown; gateHeld is closed once it holds the gate.
	gateRequest sync.Once
	gateHeld    = make(chan struct{})
)

// tryCloseBlockApplyWithin asks for the gate exclusively and waits up to wait
// for it. It reports whether the gate is held.
//
// The request is a blocking Lock on a goroutine, made once per process and
// never cancelled. A pending writer makes NEW EnterBlockApply calls wait, so
// applies that were already running finish and the gate is taken even when
// block applies keep arriving (sync catch-up). Polling TryLock instead could
// lose to a steady stream of overlapping applies for the whole wait, and the
// close would always be skipped.
//
// If wait runs out the request stays pending: it takes the gate as soon as
// the running applies finish, and new applies keep waiting, which is what a
// shutdown wants. A later call waits on the same request.
//
// No block apply nests a second EnterBlockApply: processBlockTransactions is
// only entered from top-level callers (sync, propagation, legacy follow,
// broadcast), and every store callback they pass is DB_OPs.StoreZKBlock, which
// writes the block and starts no other apply. An apply may wait for another
// apply of the same block (acquireBlockApplyLock), but both already hold the
// gate shared and neither takes it again, so a pending writer cannot deadlock
// an apply.
func tryCloseBlockApplyWithin(wait time.Duration) bool {
	gateRequest.Do(func() {
		go func() {
			blockApplyGate.Lock() // never released: held until exit
			close(gateHeld)
		}()
	})
	select {
	case <-gateHeld:
		return true
	case <-time.After(wait):
		return false
	}
}
