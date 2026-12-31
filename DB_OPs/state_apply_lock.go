// MODULE: DB_OPs/state_apply_lock
// PURPOSE: Process-wide mutual exclusion between the account-state writers:
//          live block execution, reconciliation apply and account sync.
//
// INVARIANT: a balance write is correct only if no other writer commits to
// the same account between this writer's base read and its commit. Live
// execution, reconciliation and account sync run read→modify→commit cycles on
// account documents; this mutex makes each cycle atomic with respect to the
// others. They all run in this process, so in-process locking is
// sufficient — no distributed coordination needed.
//
// SCOPE. Three paths write `address:` records through this lock:
//
//	live path   messaging/BlockProcessing processTransaction (marker check →
//	            stage reads → commit), and the revoke+rollback pair
//	recon path  ApplyBlockRecon (marker filter → base reads → delta commit)
//	sync path   BatchRestoreAccounts, driven by the Redis drain worker and by
//	            writeAccountsDirect when Redis is unavailable. It takes the lock
//	            once PER ACCOUNT (restoreAccountMerged), never for a whole batch,
//	            so it holds a block apply up by at most one account write
//
// The lock makes each cycle whole; it does not decide which value is newer. The
// sync path still depends on mergeAccountForWrite for that: last-writer-wins on
// UpdatedAt, plus the zero-balance guard (isZeroBalanceString). The live and
// recon paths bypass the merge via BatchPutAccountsAuthoritative (raw write; see
// authoritative_write.go). That comparison failed once before, when UpdatedAt was
// stored in seconds while sync wrote nanoseconds, so every sync write won.
//
// Do not read the INVARIANT paragraph as "no concurrent writer is possible":
// single-account writes outside block apply (CreateAccount,
// UpdateAccountBalance and their callers) do not take this lock.
//
// RULES:
//   - Acquire ONLY around a complete read→decide→commit cycle. Never hold
//     across network calls unrelated to the commit.
//   - Never nest: none of the holders call each other. This is a plain
//     sync.Mutex and is NOT reentrant — a second acquire on the same goroutine
//     deadlocks. Verify the call graph before adding a holder.
//   - Lock hold time is bounded by one commit batch (historically one ImmuDB
//     ExecAll, worst case ~15 s under
//     load). Both paths were already DB-serialized in practice; consistency
//     is worth the serialization.

package DB_OPs

import (
	"sync"
	"time"
)

var stateApplyMu sync.Mutex

// LockStateApply acquires the global state-application lock.
func LockStateApply() { stateApplyMu.Lock() }

// UnlockStateApply releases the global state-application lock.
func UnlockStateApply() { stateApplyMu.Unlock() }

// TryLockStateApplyWithin tries to take the state-apply lock for up to wait
// and reports whether it got it. Used at shutdown, where blocking forever on
// a stuck writer is not acceptable. The caller owns the lock on true.
func TryLockStateApplyWithin(wait time.Duration) bool {
	deadline := time.Now().Add(wait)
	for {
		if stateApplyMu.TryLock() {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(5 * time.Millisecond)
	}
}
