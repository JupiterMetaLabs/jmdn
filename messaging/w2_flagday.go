package messaging

// W2 flag day (L2) startup checks. Seed v2, the locking rule and the growing
// committee switch on together at one fleet-agreed height L2, and the 2/3
// vote rules (L1) must already be on by then (locking under the old
// YES > NO rule is not the W2 design):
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
	if c.VoteRulesV2FromHeight == 0 || c.VoteRulesV2FromHeight > l2 {
		return fmt.Errorf("consensus.seed_v2_from_height %d needs consensus.vote_rules_v2_from_height set at or below it (is %d): locking must run under the 2/3-of-pool vote rule", l2, c.VoteRulesV2FromHeight)
	}
	if c.PeriodCapRaiseFromHeight == 0 || c.PeriodCapRaiseFromHeight > l2 {
		return fmt.Errorf("consensus.seed_v2_from_height %d needs consensus.period_cap_raise_from_height set at or below it (is %d): otherwise a height can freeze at period 1024", l2, c.PeriodCapRaiseFromHeight)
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
