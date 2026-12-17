package metrics

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

// W1: every series exists from start (rate() reads 0 before the first round)
// and the count is fixed: nothing grows with heights, peers or blocks.
func TestConsensusRoundMetrics_SeriesFixedAtInit(t *testing.T) {
	checks := []struct {
		name string
		got  int
		want int
	}{
		{"jmdn_consensus_step_seconds", testutil.CollectAndCount(ConsensusStepSeconds), len(ConsensusSteps)},
		{"jmdn_consensus_round_seconds", testutil.CollectAndCount(ConsensusRoundSeconds), 1 + len(ConsensusRoundReasons)},
		{"jmdn_consensus_result_seconds", testutil.CollectAndCount(ConsensusResultSeconds), len(ConsensusResultOutcomes)},
		{"jmdn_locking_phase_seconds", testutil.CollectAndCount(LockingPhaseSeconds), len(LockingPhases) * 2},
		{"jmdn_locking_refusals_total", testutil.CollectAndCount(LockingRefusalsTotal), len(LockingPhases) * len(LockingRefusalReasons)},
		{"jmdn_consensus_period_changes_total", testutil.CollectAndCount(ConsensusPeriodChangesTotal), 2},
		{"jmdn_crdt_sync_windows_total", testutil.CollectAndCount(CRDTSyncWindowsTotal), 2},
		{"jmdn_crdt_sync_window_seconds", testutil.CollectAndCount(CRDTSyncWindowSeconds), 2},
		{"jmdn_crdt_sync_reshares_total", testutil.CollectAndCount(CRDTSyncResharesTotal), 3},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s: %d series, want %d", c.name, c.got, c.want)
		}
	}
}

// A wire phase name a peer controls can never create a new series.
func TestLockingPhaseLabel(t *testing.T) {
	for in, want := range map[string]string{
		"prepare": "prepare", "commit": "commit", "timeout": "timeout", "body": "body",
		"": "other", "PREPARE": "other", "evil-phase": "other",
	} {
		if got := LockingPhaseLabel(in); got != want {
			t.Errorf("LockingPhaseLabel(%q) = %q, want %q", in, got, want)
		}
	}
}
