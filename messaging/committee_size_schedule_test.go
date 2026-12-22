package messaging

import (
	"testing"

	"gossipnode/config/settings"
)

// withSizeSchedule installs a max_validators_schedule for one test.
func withSizeSchedule(t *testing.T, steps ...settings.CommitteeSizeStep) {
	t.Helper()
	prev := committeeSizeSchedule
	t.Cleanup(func() { committeeSizeSchedule = prev })
	committeeSizeSchedule = func() []settings.CommitteeSizeStep { return steps }
}

// The cap at a height is the last schedule entry at or below it, and
// max_validators below the first entry.
func TestCommitteeSizeLimitAt(t *testing.T) {
	base := committeeSizeLimit()
	withSizeSchedule(t,
		settings.CommitteeSizeStep{FromHeight: 5000, MaxValidators: 10},
		settings.CommitteeSizeStep{FromHeight: 9000, MaxValidators: 17},
	)
	for _, c := range []struct {
		height uint64
		want   int
	}{{0, base}, {4999, base}, {5000, 10}, {8999, 10}, {9000, 17}, {1 << 62, 17}} {
		if got := committeeSizeLimitAt(c.height); got != c.want {
			t.Errorf("height %d: %d, want %d", c.height, got, c.want)
		}
	}
	withSizeSchedule(t)
	if got := committeeSizeLimitAt(1 << 40); got != base {
		t.Fatalf("empty schedule: %d, want max_validators %d", got, base)
	}
}

// Changing the committee size on a running chain: blocks before the change
// keep the committee they were certified with (a node catching up rebuilds
// the same seats), blocks from it seat the new size, and growth applies on
// top of the new base.
func TestCommitteeSizeSchedule_RunningChain(t *testing.T) {
	wireEligibility(t, 14)
	enableV2(t)
	prevGrowth := committeeGrowthFromHeight
	t.Cleanup(func() { committeeGrowthFromHeight = prevGrowth })
	committeeGrowthFromHeight = func() uint64 { return 4000 }

	// Before the change is configured: the committee of an old block.
	before, err := SelectCommittee(round(4500, 0))
	if err != nil {
		t.Fatal(err)
	}
	if len(before) != 7 {
		t.Fatalf("old block: %d seated, want 7", len(before))
	}

	withSizeSchedule(t, settings.CommitteeSizeStep{FromHeight: 5000, MaxValidators: 10})

	// The same old block after the change is configured: same seats.
	after, err := SelectCommittee(round(4500, 0))
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(before) {
		t.Fatalf("old block re-derived with %d seats, was certified with %d", len(after), len(before))
	}
	for i := range before {
		if before[i].PeerID != after[i].PeerID {
			t.Fatal("old block re-derived with different members: a node catching up would refuse its certificate")
		}
	}

	for _, c := range []struct {
		height, period uint64
		k, q           int
	}{
		{4999, 0, 7, 5},
		{5000, 0, 10, 7},
		{5000, 9, 10, 7},
		{5000, 10, 12, 8}, // + ceil(14/10) = 2 per band
		{5000, 20, 14, 10},
		{5000, 30, 14, 10}, // capped at the pool
	} {
		seated, err := SelectCommittee(round(c.height, c.period))
		if err != nil {
			t.Fatal(err)
		}
		if len(seated) != c.k || ByzantineQuorum(len(seated)) != c.q {
			t.Errorf("h=%d p=%d: %d seated (quorum %d), want %d (quorum %d)",
				c.height, c.period, len(seated), ByzantineQuorum(len(seated)), c.k, c.q)
		}
		if n, err := memberCommitteeSize(blockAt(c.height, c.period)); err != nil || n != c.k {
			t.Errorf("h=%d p=%d: members size their round %d (%v), want %d", c.height, c.period, n, err, c.k)
		}
	}
}

func TestValidateCommitteeSizeSchedule(t *testing.T) {
	cfg := settings.Get()
	prev := cfg.Consensus
	prevV2 := CommitteeV2Enabled
	t.Cleanup(func() { cfg.Consensus = prev; CommitteeV2Enabled = prevV2 })
	CommitteeV2Enabled = true
	cfg.Consensus.CommitteeGrowthFromHeight = 4000
	step := func(h uint64, k int) settings.CommitteeSizeStep {
		return settings.CommitteeSizeStep{FromHeight: h, MaxValidators: k}
	}

	cfg.Consensus.MaxValidatorsSchedule = nil
	if err := ValidateCommitteeSizeSchedule(); err != nil {
		t.Fatalf("empty schedule must pass: %v", err)
	}
	cfg.Consensus.MaxValidatorsSchedule = []settings.CommitteeSizeStep{step(4000, 10), step(9000, 17)}
	if err := ValidateCommitteeSizeSchedule(); err != nil {
		t.Fatalf("a valid schedule must pass: %v", err)
	}
	for name, s := range map[string][]settings.CommitteeSizeStep{
		"height 0":           {step(0, 10)},
		"out of order":       {step(9000, 17), step(5000, 10)},
		"repeated height":    {step(5000, 10), step(5000, 12)},
		"zero size":          {step(5000, 0)},
		"below growth":       {step(3999, 10)},
		"second below first": {step(5000, 10), step(4500, 12)},
	} {
		cfg.Consensus.MaxValidatorsSchedule = s
		if ValidateCommitteeSizeSchedule() == nil {
			t.Errorf("%s: must refuse to start", name)
		}
	}

	cfg.Consensus.MaxValidatorsSchedule = []settings.CommitteeSizeStep{step(5000, 10)}
	cfg.Consensus.CommitteeGrowthFromHeight = 0
	if ValidateCommitteeSizeSchedule() == nil {
		t.Error("growth off: must refuse to start")
	}
	cfg.Consensus.CommitteeGrowthFromHeight = 4000
	CommitteeV2Enabled = false
	if ValidateCommitteeSizeSchedule() == nil {
		t.Error("committee v2 off: must refuse to start")
	}
}
