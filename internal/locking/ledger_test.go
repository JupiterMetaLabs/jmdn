package locking

import "testing"

func durable(st *memStore) *Ledger {
	l := NewLedger()
	l.SetStore(st, "lk:")
	return l
}

func TestPrepare_PeriodZeroNeedsNoTC(t *testing.T) {
	l := NewLedger()
	if r := l.Prepare(5, 0, "A", consensusHash("A", 0), nil, nil); r != None {
		t.Fatalf("prepare at period 0: %v", r)
	}
	if r := l.Prepare(5, 0, "A", consensusHash("A", 0), nil, nil); r != None {
		t.Fatalf("re-preparing the same block must be idempotent: %v", r)
	}
	if r := l.Prepare(5, 0, "B", consensusHash("B", 0), nil, nil); r != Conflict {
		t.Fatalf("a second block at the same period must conflict, got %v", r)
	}
}

func TestPrepare_PeriodZeroRespectsLock(t *testing.T) {
	l := NewLedger()
	_ = l.Commit(5, 0, makePQC(5, 0, "A", "m1", "m2", "m3"))
	if r := l.Prepare(5, 0, "B", consensusHash("B", 0), nil, nil); r != Locked {
		t.Fatalf("locked on A at period 0, B at period 0 must be refused, got %v", r)
	}
}

func TestPrepare_LaterPeriodNeedsTC(t *testing.T) {
	l := NewLedger()
	if r := l.Prepare(5, 1, "A", consensusHash("A", 1), nil, nil); r != Unjustified {
		t.Fatalf("period 1 without TC(0) must be refused, got %v", r)
	}
	if r := l.Prepare(5, 2, "A", consensusHash("A", 2), makeTC(5, 0), nil); r != Unjustified {
		t.Fatalf("period 2 with TC(0) instead of TC(1) must be refused, got %v", r)
	}
	if r := l.Prepare(5, 1, "A", consensusHash("A", 1), makeTC(6, 0), nil); r != Unjustified {
		t.Fatalf("a TC for another height must be refused, got %v", r)
	}
	if r := l.Prepare(5, 1, "A", consensusHash("A", 1), makeTC(5, 0), nil); r != None {
		t.Fatalf("period 1 with TC(0) and no lock: %v", r)
	}
}

func TestPrepare_ValueRule(t *testing.T) {
	l := NewLedger()
	high := makePQC(5, 0, "A", "m1", "m2", "m3")
	if r := l.Prepare(5, 1, "B", consensusHash("B", 1), makeTC(5, 0), high); r != Unjustified {
		t.Fatalf("TC names A, proposal B must be refused, got %v", r)
	}
	if r := l.Prepare(5, 1, "A", consensusHash("A", 1), makeTC(5, 0), high); r != None {
		t.Fatalf("TC names A, proposal A: %v", r)
	}
}

func TestLock(t *testing.T) {
	l := NewLedger()
	q0 := makePQC(5, 0, "A", "m1", "m2", "m3")
	if r := l.Commit(5, 0, q0); r != None {
		t.Fatalf("commit: %v", r)
	}
	lk, _ := l.LockAt(5)
	if lk == nil || !SameBlockHash(lk.Block, "A") || lk.Period != 0 {
		t.Fatalf("must be locked on A@0, got %+v", lk)
	}
	// Locked on A: B at period 1 with an empty TC is refused.
	if r := l.Prepare(5, 1, "B", consensusHash("B", 1), makeTC(5, 0), nil); r != Locked {
		t.Fatalf("locked on A, B must be refused, got %v", r)
	}
	// A again at a later period is fine (same BlockHash, new ConsensusHash).
	if r := l.Prepare(5, 1, "A", consensusHash("A", 1), makeTC(5, 0), nil); r != None {
		t.Fatalf("locked on A, A again must be allowed: %v", r)
	}
	// A certificate above the lock unlocks: B prepared at period 2 with a TC
	// carrying B@1.
	l2 := NewLedger()
	_ = l2.Commit(5, 0, q0)
	qB1 := makePQC(5, 1, "B", "m2", "m3", "m4")
	if r := l2.Prepare(5, 2, "B", consensusHash("B", 2), makeTC(5, 1), qB1); r != None {
		t.Fatalf("a higher certificate must release the lock: %v", r)
	}
	// A certificate at or below the lock does not.
	l3 := NewLedger()
	q1 := makePQC(5, 1, "A", "m1", "m2", "m3")
	_ = l3.Commit(5, 1, q1)
	qB0 := makePQC(5, 0, "B", "m1", "m2", "m4")
	if r := l3.Prepare(5, 2, "B", consensusHash("B", 2), makeTC(5, 1), qB0); r != Locked && r != Unjustified {
		t.Fatalf("a lower certificate must not release the lock, got %v", r)
	}
	// Committing at a lower period does not lower the lock.
	_ = l3.Commit(5, 0, makePQC(5, 0, "A", "m1", "m2", "m3"))
	if lk, _ := l3.LockAt(5); lk.Period != 1 {
		t.Fatalf("lock must stay at period 1, got %d", lk.Period)
	}
}

func TestCommit_Rules(t *testing.T) {
	l := NewLedger()
	if r := l.Commit(5, 1, makePQC(5, 0, "A", "m1")); r != Unjustified {
		t.Fatalf("a certificate for another period must be refused, got %v", r)
	}
	if r := l.Commit(5, 0, makePQC(5, 0, "A", "m1")); r != None {
		t.Fatalf("commit: %v", r)
	}
	if r := l.Commit(5, 0, makePQC(5, 0, "A", "m2")); r != None {
		t.Fatalf("committing the same block again must be idempotent: %v", r)
	}
	if r := l.Commit(5, 0, makePQC(5, 0, "B", "m1")); r != Conflict {
		t.Fatalf("a second block at the same period must conflict, got %v", r)
	}
}

func TestTimeout_Rules(t *testing.T) {
	l := NewLedger()
	if _, r := l.Timeout(5, 1, nil, nil); r != Unjustified {
		t.Fatalf("timeout at period 1 without TC(0) must be refused, got %v", r)
	}
	rep, r := l.Timeout(5, 0, nil, nil)
	if r != None || rep != nil {
		t.Fatalf("timeout at period 0, nothing to report: %v %+v", r, rep)
	}
	// After timing out, nothing more is signed at that period.
	if r := l.Prepare(5, 0, "A", consensusHash("A", 0), nil, nil); r != TimedOut {
		t.Fatalf("prepare after timeout must be refused, got %v", r)
	}
	if r := l.Commit(5, 0, makePQC(5, 0, "A", "m1")); r != TimedOut {
		t.Fatalf("commit after timeout must be refused, got %v", r)
	}

	// The report is the higher of the lock and the TC's certificate.
	l2 := NewLedger()
	q0 := makePQC(5, 0, "A", "m1", "m2", "m3")
	_ = l2.Commit(5, 0, q0)
	rep, _ = l2.Timeout(5, 0, nil, nil)
	if rep == nil || rep.BlockHash != "A" {
		t.Fatalf("a locked member reports its lock, got %+v", rep)
	}
	q1 := makePQC(5, 1, "B", "m2", "m3", "m4")
	rep, _ = l2.Timeout(5, 2, makeTC(5, 1), q1)
	if rep == nil || rep.BlockHash != "B" || rep.Period != 1 {
		t.Fatalf("the TC's higher certificate must be carried forward, got %+v", rep)
	}
	// Repeating a timeout returns the first report.
	again, _ := l2.Timeout(5, 2, makeTC(5, 1), nil)
	if again == nil || again.BlockHash != "B" {
		t.Fatalf("a repeated timeout must return the recorded report, got %+v", again)
	}
}

func TestDurable_RestartKeepsLockAndTimeout(t *testing.T) {
	st := newMemStore()
	l := durable(st)
	q0 := makePQC(5, 0, "A", "m1", "m2", "m3")
	if r := l.Commit(5, 0, q0); r != None {
		t.Fatalf("commit: %v", r)
	}
	if _, r := l.Timeout(5, 1, makeTC(5, 0), nil); r != None {
		t.Fatalf("timeout: %v", r)
	}

	restarted := durable(st)
	lk, err := restarted.LockAt(5)
	if err != nil || lk == nil || !SameBlockHash(lk.Block, "A") || lk.PQC == nil || lk.PQC.BlockHash != "A" {
		t.Fatalf("lock must survive a restart: %+v %v", lk, err)
	}
	if r := restarted.Prepare(5, 2, "B", consensusHash("B", 2), makeTC(5, 1), nil); r != Locked {
		t.Fatalf("after restart, B must still be refused, got %v", r)
	}
	if r := restarted.Prepare(5, 1, "A", consensusHash("A", 1), makeTC(5, 0), nil); r != TimedOut {
		t.Fatalf("after restart, the timeout at period 1 must still hold, got %v", r)
	}
}

func TestDurable_WriteFailureRefusesAndChangesNothing(t *testing.T) {
	st := newMemStore()
	l := durable(st)
	st.failPut = true
	if r := l.Commit(5, 0, makePQC(5, 0, "A", "m1")); r != Unavailable {
		t.Fatalf("a failed write must refuse, got %v", r)
	}
	if lk, _ := l.LockAt(5); lk != nil {
		t.Fatalf("a refused commit must not lock, got %+v", lk)
	}
	if r := l.Prepare(5, 0, "A", consensusHash("A", 0), nil, nil); r != Unavailable {
		t.Fatalf("a failed write must refuse, got %v", r)
	}
	st.failPut = false
	if r := l.Prepare(5, 0, "B", consensusHash("B", 0), nil, nil); r != None {
		t.Fatalf("nothing was recorded, so B is free: %v", r)
	}
}

func TestDurable_ReadFailureRefuses(t *testing.T) {
	st := newMemStore()
	l := durable(st)
	st.failGet = true
	if r := l.Prepare(5, 0, "A", consensusHash("A", 0), nil, nil); r != Unavailable {
		t.Fatalf("a failed read must refuse, got %v", r)
	}
	if _, r := l.Timeout(5, 0, nil, nil); r != Unavailable {
		t.Fatalf("a failed read must refuse, got %v", r)
	}
}

func TestForgetThrough(t *testing.T) {
	st := newMemStore()
	l := durable(st)
	_ = l.Commit(5, 0, makePQC(5, 0, "A", "m1"))
	l.ForgetThrough(5)
	if r := l.Prepare(5, 1, "A", consensusHash("A", 1), makeTC(5, 0), nil); r != Committed {
		t.Fatalf("a committed height must be refused, got %v", r)
	}
	l.ForgetThrough(5 + commitMargin)
	if len(st.m) != 0 {
		t.Fatalf("records commitMargin below the tip must be removed from the store, left %d", len(st.m))
	}
	l.ForgetThrough(3) // the tip never moves down
	if r := l.Prepare(4+commitMargin, 0, "A", consensusHash("A", 0), nil, nil); r != Committed {
		t.Fatalf("the tip must not move down, got %v", r)
	}
}

// Records written before a restart are found and dropped once the committed
// tip passes them.
func TestForgetThrough_DropsRecordsFromBeforeRestart(t *testing.T) {
	st := newMemStore()
	l := durable(st)
	for h := uint64(100); h <= 110; h++ {
		if r := l.Prepare(h, 0, "A", consensusHash("A", 0), nil, nil); r != None {
			t.Fatalf("prepare at %d: %v", h, r)
		}
	}
	restarted := durable(st)
	restarted.ForgetThrough(105) // the recovered tip at start
	restarted.ForgetThrough(200)
	if len(st.m) != 0 {
		t.Fatalf("records from before the restart must be dropped, left %d", len(st.m))
	}
}

// A member locked at a later period refuses to time out of an earlier one
// (its report would be above the period and never count), records nothing,
// and still times out of the period of its lock.
func TestTimeout_LockedAbovePeriod(t *testing.T) {
	cs := map[uint64]Committee{0: seats("m1", "m2", "m3", "m4"), 1: seats("m1", "m2", "m3", "m4"), 2: seats("m1", "m2", "m3", "m4")}
	v := verifierFor(cs)
	l := NewLedger()
	q2 := makePQC(5, 2, "A", "m1", "m2", "m3")
	if r := l.Commit(5, 2, q2); r != None {
		t.Fatalf("commit: %v", r)
	}
	if rep, r := l.Timeout(5, 0, nil, nil); r != LockedAbove || rep != nil {
		t.Fatalf("timeout of a period below the lock must be refused, got %v %+v", r, rep)
	}
	// Nothing was recorded for period 0.
	if _, out := l.heights[5].TimedOut[pkey(0)]; out {
		t.Fatal("a refused timeout must not be recorded")
	}
	// At the lock's own period the report is valid.
	tc1 := makeTC(5, 1, makeTimeout("m1", 5, 1, nil), makeTimeout("m2", 5, 1, nil), makeTimeout("m3", 5, 1, nil))
	rep, r := l.Timeout(5, 2, tc1, nil)
	if r != None || rep == nil || rep.Period != 2 {
		t.Fatalf("timeout at the lock's period: %v %+v", r, rep)
	}
	if err := v.VerifyTimeout(5, 2, makeTimeout("m4", 5, 2, rep)); err != nil {
		t.Fatalf("the report must count toward TC(2): %v", err)
	}
}
