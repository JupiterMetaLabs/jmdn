package messaging

import (
	"testing"

	"gossipnode/config"
	"gossipnode/config/settings"
)

func TestFormulaCommitteeSize(t *testing.T) {
	for _, c := range []struct{ pool, limit, want int }{
		{0, 25, 0}, {3, 25, 3}, {9, 25, 7}, {14, 25, 10}, {19, 25, 12}, {29, 25, 17},
		{44, 25, 25}, {49, 25, 25}, {100, 25, 25}, {100, 0, 53},
	} {
		if got := config.FormulaCommitteeSize(c.pool, c.limit); got != c.want {
			t.Errorf("pool %d limit %d: %d, want %d", c.pool, c.limit, got, c.want)
		}
	}
}

// From the formula height the committee follows the pool (14 validators ->
// 10, quorum 7; growth +2 per band); below it, blocks keep max_validators, so
// an old block re-derives the committee it was certified with.
func TestCommitteeSizeFormula_RunningChain(t *testing.T) {
	wireEligibility(t, 14)
	enableV2(t)
	prevG, prevF := committeeGrowthFromHeight, committeeSizeFormulaFromHeight
	t.Cleanup(func() { committeeGrowthFromHeight, committeeSizeFormulaFromHeight = prevG, prevF })
	committeeGrowthFromHeight = func() uint64 { return 4000 }

	before, err := SelectCommittee(round(4500, 0))
	if err != nil {
		t.Fatal(err)
	}
	committeeSizeFormulaFromHeight = func() uint64 { return 5000 }
	after, err := SelectCommittee(round(4500, 0))
	if err != nil {
		t.Fatal(err)
	}
	if len(before) != 7 || len(after) != 7 {
		t.Fatalf("old block: %d then %d seats, want 7 both", len(before), len(after))
	}
	for i := range before {
		if before[i].PeerID != after[i].PeerID {
			t.Fatal("old block re-derived with different members")
		}
	}
	for _, c := range []struct {
		height, period uint64
		k, q           int
	}{{4999, 0, 7, 5}, {5000, 0, 10, 7}, {5000, 9, 10, 7}, {5000, 10, 12, 8}, {5000, 20, 14, 10}} {
		seated, err := SelectCommittee(round(c.height, c.period))
		if err != nil {
			t.Fatal(err)
		}
		if len(seated) != c.k || ByzantineQuorum(len(seated)) != c.q {
			t.Errorf("h=%d p=%d: %d seated, want %d (quorum %d)", c.height, c.period, len(seated), c.k, c.q)
		}
		if n, err := memberCommitteeSize(blockAt(c.height, c.period)); err != nil || n != c.k {
			t.Errorf("h=%d p=%d: members size %d (%v), want %d", c.height, c.period, n, err, c.k)
		}
	}
}

func TestValidateCommitteeSizeFormula(t *testing.T) {
	cfg := settings.Get()
	prev, prevV2 := cfg.Consensus, CommitteeV2Enabled
	t.Cleanup(func() { cfg.Consensus = prev; CommitteeV2Enabled = prevV2 })
	CommitteeV2Enabled = true
	cfg.Consensus.MaxValidatorsSchedule = nil
	cfg.Consensus.CommitteeGrowthFromHeight, cfg.Consensus.CommitteeSizeFormulaFromHeight, cfg.Consensus.CommitteeSizeCap = 4000, 5000, 25
	if err := ValidateCommitteeSizeSchedule(); err != nil {
		t.Fatalf("valid: %v", err)
	}
	cfg.Consensus.CommitteeSizeFormulaFromHeight = 3999
	if ValidateCommitteeSizeSchedule() == nil {
		t.Error("formula below the growth height must refuse to start")
	}
	cfg.Consensus.CommitteeSizeFormulaFromHeight, cfg.Consensus.CommitteeSizeCap = 5000, -1
	if ValidateCommitteeSizeSchedule() == nil {
		t.Error("negative cap must refuse to start")
	}
	cfg.Consensus.CommitteeSizeCap = 25
	CommitteeV2Enabled = false
	if ValidateCommitteeSizeSchedule() == nil {
		t.Error("without committee v2 must refuse to start")
	}
}
