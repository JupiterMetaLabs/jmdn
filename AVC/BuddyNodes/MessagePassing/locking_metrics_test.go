package MessagePassing

import (
	"errors"
	"testing"

	"gossipnode/config"
	"gossipnode/internal/locking"
	"gossipnode/metrics"

	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
)

func refusals(phase, reason string) float64 {
	return testutil.ToFloat64(metrics.LockingRefusalsTotal.WithLabelValues(phase, reason))
}

func memberPhaseCount(t *testing.T, phase string) uint64 {
	t.Helper()
	m, ok := metrics.LockingPhaseSeconds.WithLabelValues(phase, metrics.LockingRoleMember).(prometheus.Metric)
	if !ok {
		t.Fatal("phase histogram is not a metric")
	}
	var pb dto.Metric
	if err := m.Write(&pb); err != nil {
		t.Fatal(err)
	}
	return pb.GetHistogram().GetSampleCount()
}

// expectRefusal runs fn and checks it was refused, counted once under
// (phase, reason), and kept its error text.
func expectRefusal(t *testing.T, phase, reason, wantText string, fn func() error) {
	t.Helper()
	before, beforeCount := refusals(phase, reason), memberPhaseCount(t, phase)
	err := fn()
	if err == nil {
		t.Fatalf("%s: want a refusal (%s), got none", phase, reason)
	}
	if got := refusals(phase, reason) - before; got != 1 {
		t.Fatalf("%s: refusals{reason=%q} rose by %v, want 1 (err: %v)", phase, reason, got, err)
	}
	if got := memberPhaseCount(t, phase) - beforeCount; got != 1 {
		t.Fatalf("%s: phase histogram rose by %d, want 1", phase, got)
	}
	if wantText != "" && err.Error() != wantText {
		t.Fatalf("%s: error text %q, want %q (the answer to the sequencer must not change)", phase, err.Error(), wantText)
	}
}

// W1: every member refusal is counted once, under a fixed reason, and an
// accepted request is timed but not counted as refused.
func TestLockingMetrics_PrepareReasons(t *testing.T) {
	setupLocking(t)

	before := memberPhaseCount(t, metrics.LockingPhasePrepare)
	var refusedBefore float64
	for _, r := range metrics.LockingRefusalReasons {
		refusedBefore += refusals(metrics.LockingPhasePrepare, r)
	}
	if _, err := lockingPrepare(10, 0, "0xa", lkChA0, nil); err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if got := memberPhaseCount(t, metrics.LockingPhasePrepare) - before; got != 1 {
		t.Fatalf("accepted prepare: histogram rose by %d, want 1", got)
	}
	var refusedAfter float64
	for _, r := range metrics.LockingRefusalReasons {
		refusedAfter += refusals(metrics.LockingPhasePrepare, r)
	}
	if refusedAfter != refusedBefore {
		t.Fatal("an accepted prepare must not count as refused")
	}

	expectRefusal(t, metrics.LockingPhasePrepare, metrics.RefusalConflict, "prepare refused: conflict", func() error {
		_, err := lockingPrepare(10, 0, "0xb", "0xch-b-0", nil)
		return err
	})
	expectRefusal(t, metrics.LockingPhasePrepare, metrics.RefusalBadCertificate, "period 1 needs the timeout certificate of period 0", func() error {
		_, err := lockingPrepare(10, 1, "0xa", "0xch-a-1", nil)
		return err
	})
	expectRefusal(t, metrics.LockingPhasePrepare, metrics.RefusalPeriodCap, "", func() error {
		_, err := lockingPrepare(10, ^uint64(0), "0xa", "0xch", nil)
		return err
	})
	lockingVerifierAt = nil
	expectRefusal(t, metrics.LockingPhasePrepare, metrics.RefusalVerifier, "locking verifier not wired", func() error {
		_, err := lockingPrepare(10, 0, "0xa", "0xch", nil)
		return err
	})
}

func TestLockingMetrics_CommitReasons(t *testing.T) {
	setupLocking(t)
	expectRefusal(t, metrics.LockingPhaseCommit, metrics.RefusalBadCertificate, "commit request carries no prepare certificate", func() error {
		_, err := lockingCommit(nil)
		return err
	})
	expectRefusal(t, metrics.LockingPhaseCommit, metrics.RefusalNotLocking, "height 9 is not under the locking rule", func() error {
		_, err := lockingCommit(lkPQC(9, 0, "0xa", "0xch", "self", "m2", "m3"))
		return err
	})
	expectRefusal(t, metrics.LockingPhaseCommit, metrics.RefusalBadCertificate, "", func() error {
		_, err := lockingCommit(lkPQC(10, 0, "0xa", lkChA0, "m2", "m3")) // below quorum
		return err
	})
	expectRefusal(t, metrics.LockingPhaseCommit, metrics.RefusalNoLocalBlock, "no local copy of block 0xb", func() error {
		_, err := lockingCommit(lkPQC(10, 0, "0xb", lkChA0, "self", "m2", "m3"))
		return err
	})
	expectRefusal(t, metrics.LockingPhaseCommit, metrics.RefusalProposalMismatch, "", func() error {
		_, err := lockingCommit(lkPQC(10, 1, "0xa", lkChA0, "self", "m2", "m3"))
		return err
	})
}

func TestLockingMetrics_TimeoutReasons(t *testing.T) {
	setupLocking(t)
	expectRefusal(t, metrics.LockingPhaseTimeout, metrics.RefusalNotLocking, "height 9 is not under the locking rule", func() error {
		_, err := lockingTimeout("self", 9, 0, nil)
		return err
	})
	// A first timeout above period 0 without TC(p-1): the ledger refuses.
	expectRefusal(t, metrics.LockingPhaseTimeout, metrics.RefusalUnjustified, "timeout refused: unjustified", func() error {
		_, err := lockingTimeout("self", 10, 1, nil)
		return err
	})
}

// Every ledger refusal maps to its own name, which is in the fixed list.
func TestLedgerReasonCoversEveryRefusal(t *testing.T) {
	for r := locking.Conflict; r <= locking.LockedAbove; r++ {
		if got := ledgerReason(r); got == metrics.RefusalOther || got != r.String() {
			t.Errorf("ledgerReason(%v) = %q, want %q (add it to metrics.LockingRefusalReasons)", r, got, r.String())
		}
	}
	if got := ledgerReason(locking.None); got != metrics.RefusalOther {
		t.Errorf("ledgerReason(None) = %q, want other", got)
	}
}

// Review follow-up: refusals written before a phase function runs are
// counted too, under the requester-check reasons, with their text unchanged.
func TestLockingMetrics_EarlyRefusals(t *testing.T) {
	prev := lockingAuthorizeSender
	t.Cleanup(func() { lockingAuthorizeSender = prev })

	lockingAuthorizeSender = func(string, bool) (bool, bool) { return true, false } // no pin
	err := lockingRequesterOK(peer.ID("x"))
	if refusalReason(err) != metrics.RefusalNoSequencerPin {
		t.Fatalf("no pin: reason %q", refusalReason(err))
	}
	if err.Error() != "locking requests need a known sequencer (consensus.sequencer_pinned_peer_id or the seed snapshot)" {
		t.Fatalf("no pin: text changed: %q", err.Error())
	}
	before := refusals(metrics.LockingPhaseCommit, metrics.RefusalNoSequencerPin)
	countEarlyRefusal(PhaseCommit, err)
	if got := refusals(metrics.LockingPhaseCommit, metrics.RefusalNoSequencerPin) - before; got != 1 {
		t.Fatalf("no pin: counter rose by %v, want 1", got)
	}

	lockingAuthorizeSender = func(string, bool) (bool, bool) { return false, true } // pinned, someone else
	err = lockingRequesterOK(peer.ID("x"))
	if refusalReason(err) != metrics.RefusalNotSequencer {
		t.Fatalf("not the sequencer: reason %q", refusalReason(err))
	}

	// An unknown wire phase lands on "other", never a new series.
	before = refusals(metrics.LockingPhaseOther, metrics.RefusalBadRequest)
	countEarlyRefusal("evil-phase", refusedFor(metrics.RefusalBadRequest, errors.New("unknown phase")))
	if got := refusals(metrics.LockingPhaseOther, metrics.RefusalBadRequest) - before; got != 1 {
		t.Fatalf("unknown phase: counter rose by %v, want 1", got)
	}
}

// Handover §9 Q1 (W2 item 7): a PREPARE that re-proposes the block the timeout
// certificate carries is signed only if the re-proposal kept every consensus
// field but the period; otherwise it is refused as fields_changed. Without
// the check wired, nothing is signed (fail closed).
func TestLockingPrepare_ReproposalFieldCheck(t *testing.T) {
	setupLocking(t)
	prev := reproposalCheck
	t.Cleanup(func() { reproposalCheck = prev })

	pqc := lkPQC(10, 0, "0xa", lkChA0, "self", "m2", "m3")
	tc0 := &locking.TC{Height: 10, Period: 0, Timeouts: []locking.Timeout{
		lkTimeout("m2", 10, 0, pqc), lkTimeout("m3", 10, 0, pqc), lkTimeout("m4", 10, 0, pqc),
	}}

	reproposalCheck = func(*config.ZKBlock, *locking.PQC) error { return errors.New("slot changed") }
	expectRefusal(t, metrics.LockingPhasePrepare, metrics.RefusalFieldsChanged, "slot changed", func() error {
		_, err := lockingPrepare(10, 1, "0xa", "0xch-a-1", tc0)
		return err
	})

	reproposalCheck = nil
	expectRefusal(t, metrics.LockingPhasePrepare, metrics.RefusalFieldsChanged, "re-proposal field check not wired", func() error {
		_, err := lockingPrepare(10, 1, "0xa", "0xch-a-1", tc0)
		return err
	})

	var checked *locking.PQC
	reproposalCheck = func(_ *config.ZKBlock, high *locking.PQC) error { checked = high; return nil }
	if _, err := lockingPrepare(10, 1, "0xa", "0xch-a-1", tc0); err != nil {
		t.Fatalf("a re-proposal that kept its fields must be prepared: %v", err)
	}
	if checked == nil || checked.BlockHash != "0xa" {
		t.Fatal("the check must run against the certificate's PQC")
	}
}
