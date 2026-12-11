package BlockProcessing

import (
	"strings"
	"testing"
	"time"
)

func TestApplyPhasesMarkAccumulatesAndSumsToTotal(t *testing.T) {
	start := time.Now()
	p := newApplyPhases(start.Add(-time.Millisecond), start)

	time.Sleep(2 * time.Millisecond)
	p.mark(phaseSnapshot)
	time.Sleep(2 * time.Millisecond)
	p.mark(phaseTxs)
	time.Sleep(2 * time.Millisecond)
	p.mark(phaseTxs) // a phase reached twice accumulates

	if p.dur[phaseSnapshot] < 2*time.Millisecond {
		t.Fatalf("snapshot = %s, want >= 2ms", p.dur[phaseSnapshot])
	}
	if p.dur[phaseTxs] < 4*time.Millisecond {
		t.Fatalf("txs = %s, want >= 4ms (two marks)", p.dur[phaseTxs])
	}
	var sum time.Duration
	for _, d := range p.dur {
		sum += d
	}
	if got := p.last.Sub(p.start); sum != got {
		t.Fatalf("phases sum to %s, want the marked span %s", sum, got)
	}
}

func TestApplyPhasesSummaryListsNonZeroPhasesInOrder(t *testing.T) {
	p := newApplyPhases(time.Now(), time.Now())
	p.dur[phaseFingerprint] = 28400 * time.Millisecond
	p.dur[phaseSnapshot] = 1500 * time.Microsecond
	p.dur[phaseStore] = 12 * time.Millisecond

	got := p.summary()
	want := "snapshot=1.5 fingerprint=28400.0 store=12.0"
	if got != want {
		t.Fatalf("summary = %q, want %q", got, want)
	}
	if strings.Contains(got, "txs=") {
		t.Fatalf("zero phase rendered: %q", got)
	}
}

func TestApplyPhaseNamesCoverEveryPhase(t *testing.T) {
	for i, n := range applyPhaseNames {
		if n == "" {
			t.Fatalf("phase %d has no name", i)
		}
	}
}
