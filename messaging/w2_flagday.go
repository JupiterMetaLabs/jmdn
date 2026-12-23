package messaging

// W2 flag day (L2) startup checks. Seed v2, the locking rule and the growing
// committee switch on together at one fleet-agreed height L2. The 2/3-of-pool
// vote rule (L1) is optional (decision 22 Dec: testnet runs without it; a
// block is still certified only by a committee quorum of PREPARE/COMMIT
// signatures); when it is set it must be on by L2:
//
//	seed_v2_from_height = locking_from_height = L2
//
// Locking without seed v2 leaves the committee draw on the parent hash (the
// sequencer can steer it); seed v2 without locking gives no lock to keep. A
// height can only freeze at the period cap (1,024) if the cap raise is not
// active by L2, so it must be.

import (
	"fmt"

	"gossipnode/config/settings"
)

// ValidateW2FlagDay refuses a configuration that cannot run the W2 rules
// safely. 0 (seed v2 off) always passes.
func ValidateW2FlagDay() error {
	if !settings.IsLoaded() {
		return nil
	}
	c := settings.Get().Consensus
	l2 := c.SeedV2FromHeight
	if l2 == 0 {
		return nil
	}
	if c.LockingFromHeight != l2 {
		return fmt.Errorf("consensus.seed_v2_from_height %d must equal consensus.locking_from_height %d (the W2 flag day switches both on at one height)", l2, c.LockingFromHeight)
	}
	if c.VoteRulesV2FromHeight > l2 {
		return fmt.Errorf("consensus.vote_rules_v2_from_height %d must be 0 (off) or at or below consensus.seed_v2_from_height %d: the 2/3-of-pool rule may not switch on after locking", c.VoteRulesV2FromHeight, l2)
	}
	if c.PeriodCapRaiseFromHeight == 0 || c.PeriodCapRaiseFromHeight > l2 {
		return fmt.Errorf("consensus.seed_v2_from_height %d needs consensus.period_cap_raise_from_height set at or below it (is %d): otherwise a height can freeze at period 1024", l2, c.PeriodCapRaiseFromHeight)
	}
	return nil
}

// ValidateCommitteeSizeSchedule refuses a consensus.max_validators_schedule
// that would give nodes different committee sizes for one round: entries out
// of order, a non-positive size, no committee v2 (the legacy paths read the
// size without a height), or an entry below the growing committee's height
// (members size their sync from the block's round only while it is active,
// so below it they would keep config.MaxMainPeers while the sequencer seats
// the new size). An empty schedule always passes.
func ValidateCommitteeSizeSchedule() error {
	if !settings.IsLoaded() {
		return nil
	}
	c := settings.Get().Consensus
	if f := c.CommitteeSizeFormulaFromHeight; f != 0 {
		if !CommitteeV2Enabled {
			return fmt.Errorf("consensus.committee_size_formula_from_height needs consensus.committee_v2")
		}
		if g := c.CommitteeGrowthFromHeight; g == 0 || f < g {
			return fmt.Errorf("consensus.committee_size_formula_from_height %d needs consensus.committee_growth_from_height set at or below it (is %d): below it members keep the fixed committee size", f, g)
		}
		if c.CommitteeSizeCap < 0 {
			return fmt.Errorf("consensus.committee_size_cap %d must be 0 (no cap) or positive", c.CommitteeSizeCap)
		}
	}
	if len(c.MaxValidatorsSchedule) == 0 {
		return nil
	}
	if !CommitteeV2Enabled {
		return fmt.Errorf("consensus.max_validators_schedule needs consensus.committee_v2 (the legacy committee paths do not read the size per height)")
	}
	var prev uint64
	for i, s := range c.MaxValidatorsSchedule {
		if s.FromHeight == 0 || s.FromHeight <= prev {
			return fmt.Errorf("consensus.max_validators_schedule[%d]: from_height %d must be above 0 and above the previous entry (%d)", i, s.FromHeight, prev)
		}
		if s.MaxValidators <= 0 {
			return fmt.Errorf("consensus.max_validators_schedule[%d]: max_validators %d must be positive", i, s.MaxValidators)
		}
		if g := c.CommitteeGrowthFromHeight; g == 0 || s.FromHeight < g {
			return fmt.Errorf("consensus.max_validators_schedule[%d]: from_height %d needs consensus.committee_growth_from_height set at or below it (is %d): below it members keep the fixed committee size", i, s.FromHeight, g)
		}
		prev = s.FromHeight
	}
	return nil
}

// W2FlagDayWarnings lists W2 settings that are allowed but probably wrong,
// printed at boot.
func W2FlagDayWarnings() []string {
	if !settings.IsLoaded() {
		return nil
	}
	c := settings.Get().Consensus
	var out []string
	if c.LockingFromHeight != 0 && c.SeedV2FromHeight == 0 {
		out = append(out, fmt.Sprintf("consensus.locking_from_height %d is set without consensus.seed_v2_from_height: committees are still drawn from the parent hash, which the sequencer can steer", c.LockingFromHeight))
	}
	if g := c.CommitteeGrowthFromHeight; g != 0 && c.SeedV2FromHeight != 0 && g != c.SeedV2FromHeight {
		out = append(out, fmt.Sprintf("consensus.committee_growth_from_height %d differs from consensus.seed_v2_from_height %d: the W2 flag day turns both on at one height", g, c.SeedV2FromHeight))
	}
	return out
}
