package messaging

import (
	"testing"

	"gossipnode/metrics"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

func periodChanges(via string) float64 {
	return testutil.ToFloat64(metrics.ConsensusPeriodChangesTotal.WithLabelValues(via))
}

// W1: each period change is counted once, by how it happened; a call that
// does not move the period counts nothing.
func TestProposerPeriods_CountsPeriodChanges(t *testing.T) {
	p := NewProposerPeriods()
	tc, hint := periodChanges(metrics.PeriodViaTC), periodChanges(metrics.PeriodViaHint)

	if !p.AdvanceWithTimeoutCertificate(10, 1) {
		t.Fatal("advance to period 1 with a TC must succeed")
	}
	if p.AdvanceWithTimeoutCertificate(10, 1) {
		t.Fatal("advancing to the same period again must do nothing")
	}
	if got := periodChanges(metrics.PeriodViaTC) - tc; got != 1 {
		t.Fatalf("via=tc rose by %v, want 1", got)
	}

	if next, _ := p.AdvanceAfterFailure(20, 4); next != 1 {
		t.Fatalf("AdvanceAfterFailure: next %d, want 1", next)
	}
	if got := periodChanges(metrics.PeriodViaHint) - hint; got != 1 {
		t.Fatalf("via=hint rose by %v, want 1", got)
	}
	if got := periodChanges(metrics.PeriodViaTC) - tc; got != 1 {
		t.Fatalf("via=tc changed by a hint advance: %v", got)
	}
}
