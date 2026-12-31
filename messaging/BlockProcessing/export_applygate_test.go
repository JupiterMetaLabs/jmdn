//go:build applygate

package BlockProcessing

import (
	"time"

	"github.com/ethereum/go-ethereum/common"
)

// SetGroupedApplyForTest pins features.grouped_apply_commit and the group
// commit budget for applygate tests. It returns a restore func.
func SetGroupedApplyForTest(on bool, budget int) func() {
	prevEnabled, prevBudget := groupedApplyEnabled, groupedApplyOpBudget
	groupedApplyEnabled = func() bool { return on }
	if budget > 0 {
		groupedApplyOpBudget = budget
	}
	return func() {
		groupedApplyEnabled, groupedApplyOpBudget = prevEnabled, prevBudget
	}
}

// ResetApplyHaltForTest clears the process-wide block-apply halt and forgets
// that its record was read, as a restart with a fresh store would.
func ResetApplyHaltForTest() {
	haltState.Lock()
	haltState.reason, haltState.recorded, haltState.loaded = "", false, false
	haltState.Unlock()
}

// ResetForRestartTest forgets the process-wide apply state a restart loses: the
// halt and the block-wide log index.
func ResetForRestartTest() {
	ResetApplyHaltForTest()
	logIdx.mu.Lock()
	logIdx.block, logIdx.next = common.Hash{}, 0
	logIdx.mu.Unlock()
	pendingFailures.Lock()
	pendingFailures.count = 0
	pendingFailures.Unlock()
}

// SetPendingHaltAfterForTest sets how long completing a recorded contract tx may
// keep failing before block apply halts. It returns a restore func.
func SetPendingHaltAfterForTest(d time.Duration) func() {
	prev := pendingHaltAfter
	pendingHaltAfter = d
	return func() { pendingHaltAfter = prev }
}
