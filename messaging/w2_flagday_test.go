package messaging

import (
	"strings"
	"testing"

	"gossipnode/config/settings"
)

func TestValidateW2FlagDay(t *testing.T) {
	cfg := settings.Get()
	prev := cfg.Consensus
	t.Cleanup(func() { cfg.Consensus = prev })
	set := func(seedV2, locking, capRaise, growth uint64) {
		cfg.Consensus.SeedV2FromHeight, cfg.Consensus.LockingFromHeight = seedV2, locking
		cfg.Consensus.PeriodCapRaiseFromHeight, cfg.Consensus.CommitteeGrowthFromHeight = capRaise, growth
		cfg.Consensus.VoteRulesV2FromHeight = 3000 // L1 before L2
	}

	set(0, 0, 0, 0)
	if err := ValidateW2FlagDay(); err != nil || len(W2FlagDayWarnings()) != 0 {
		t.Fatalf("all off must pass quietly: %v %v", err, W2FlagDayWarnings())
	}
	set(5000, 5000, 4000, 5000)
	if err := ValidateW2FlagDay(); err != nil || len(W2FlagDayWarnings()) != 0 {
		t.Fatalf("a consistent flag day must pass quietly: %v %v", err, W2FlagDayWarnings())
	}
	set(5000, 5000, 5000, 5000)
	if err := ValidateW2FlagDay(); err != nil {
		t.Fatalf("cap raise at L2 is allowed: %v", err)
	}
	for name, c := range map[string][4]uint64{
		"locking differs":    {5000, 6000, 4000, 5000},
		"locking off":        {5000, 0, 4000, 5000},
		"cap raise unset":    {5000, 5000, 0, 5000},
		"cap raise after L2": {5000, 5000, 5001, 5000},
	} {
		set(c[0], c[1], c[2], c[3])
		if ValidateW2FlagDay() == nil {
			t.Errorf("%s: must refuse to start", name)
		}
	}

	set(5000, 5000, 4000, 5000)
	cfg.Consensus.VoteRulesV2FromHeight = 0
	if err := ValidateW2FlagDay(); err != nil {
		t.Errorf("L2 without the 2/3-of-pool vote rule is allowed (rule off): %v", err)
	}
	cfg.Consensus.VoteRulesV2FromHeight = 5001
	if ValidateW2FlagDay() == nil {
		t.Error("vote rules after L2 must refuse to start")
	}
	cfg.Consensus.VoteRulesV2FromHeight = 5000
	if err := ValidateW2FlagDay(); err != nil {
		t.Errorf("vote rules at L2 are allowed: %v", err)
	}

	set(0, 5000, 4000, 0)
	if w := W2FlagDayWarnings(); len(w) != 1 || !strings.Contains(w[0], "parent hash") {
		t.Errorf("locking without seed v2 must warn: %v", w)
	}
	set(5000, 5000, 4000, 7000)
	if w := W2FlagDayWarnings(); len(w) != 1 || !strings.Contains(w[0], "committee_growth_from_height") {
		t.Errorf("growth at another height must warn: %v", w)
	}
}
