package Structs

import (
	"fmt"
	"testing"

	"gossipnode/internal/sequencerid"
)

// Majority rule (accept iff yes > no, tie rejects): stable only when the
// unseen votes, all going the other way, cannot flip the decision.
func TestStableMajority(t *testing.T) {
	cases := []struct {
		yes, no, unseen int
		want            bool
		why             string
	}{
		{24, 0, 6, true, "clear accept: 24 > 0+6"},
		{14, 10, 6, false, "close: 6 unseen NO would make 14/16 reject"},
		{14, 10, 4, false, "4 unseen NO would make a 14/14 tie = reject"},
		{14, 10, 3, true, "14 > 10+3"},
		{10, 14, 4, true, "reject stays: 4 unseen YES give a 14/14 tie = reject"},
		{10, 14, 5, false, "5 unseen YES would make 15/14 accept"},
		{5, 5, 0, true, "tie with nothing unseen is a final reject"},
		{5, 5, 1, false, "one unseen YES would accept"},
		{0, 0, 0, true, "no votes, none unseen: final reject (0 > 0 is false)"},
		{3, 0, -2, true, "negative unseen treated as 0"},
	}
	for _, c := range cases {
		if got := stableMajority(c.yes, c.no, c.unseen, 0); got != c.want {
			t.Errorf("stableMajority(%d,%d,%d)=%v want %v: %s", c.yes, c.no, c.unseen, got, c.want, c.why)
		}
	}
}

// Brute force: stableMajority is true exactly when every completion of the
// unseen votes gives the same majority decision.
func TestStableMajorityBruteForce(t *testing.T) {
	decide := func(y, n int) bool { return y > n }
	for yes := 0; yes <= 12; yes++ {
		for no := 0; no <= 12; no++ {
			for u := 0; u <= 8; u++ {
				first, same := decide(yes, no+u), true
				for k := 0; k <= u; k++ { // k of the unseen are YES
					if decide(yes+k, no+u-k) != first {
						same = false
					}
				}
				// a voter may also never vote: check partial completions too
				for k := 0; k <= u && same; k++ {
					for j := 0; j+k <= u; j++ {
						if decide(yes+k, no+j) != first {
							same = false
							break
						}
					}
				}
				if got := stableMajority(yes, no, u, 0); got != same {
					t.Fatalf("stableMajority(%d,%d,%d)=%v, brute force %v", yes, no, u, got, same)
				}
			}
		}
	}
}

// 2/3-of-pool rule: stable once yes or no reaches need; "no answer" never.
func TestStablePool(t *testing.T) {
	cases := []struct {
		yes, no, n int
		want       bool
	}{
		{20, 0, 30, true},
		{19, 0, 30, false},
		{0, 20, 30, true},
		{12, 12, 30, false},
		{24, 6, 30, true},
		{5, 0, 0, false},
	}
	for _, c := range cases {
		if got := stablePool(c.yes, c.no, c.n, 0); got != c.want {
			t.Errorf("stablePool(%d,%d,%d)=%v want %v", c.yes, c.no, c.n, got, c.want)
		}
	}
}

// decisionStable never trusts an invalid vote value; with v2 off it uses the
// testFleet installs a fleet-wide voter pool of n voters (v000..), plus the
// sequencer when seq is a real ID, and the sequencer identity seq. It returns
// the pool, which tests also use as the authorized set.
func testFleet(t *testing.T, n int, seq string) map[string]string {
	t.Helper()
	fleet := map[string]string{}
	for i := 0; i < n; i++ {
		fleet[fmt.Sprintf("v%03d", i)] = "pk"
	}
	if seq != "" && seq != sequencerid.Unknown {
		fleet[seq] = "pk"
	}
	prevF, prevS, prevM := anchoredVotersForHeightFn, sequencerForStability, marginSettings
	anchoredVotersForHeightFn = func(uint64) (map[string]string, bool, error) { return fleet, true, nil }
	sequencerForStability = func() string { return seq }
	marginSettings = func() (int, int) { return 1, 0 }
	t.Cleanup(func() { anchoredVotersForHeightFn, sequencerForStability, marginSettings = prevF, prevS, prevM })
	return fleet
}

// fleetVotes is yes YES then no NO votes from the first voters v000...
func fleetVotes(yes, no int) map[string]int8 {
	m := map[string]int8{}
	for i := 0; i < yes+no; i++ {
		v := int8(1)
		if i >= yes {
			v = -1
		}
		m[fmt.Sprintf("v%03d", i)] = v
	}
	return m
}

func majorityRules(t *testing.T) {
	t.Helper()
	prev := voteRulesV2FromHeight
	voteRulesV2FromHeight = func() uint64 { return 0 }
	t.Cleanup(func() { voteRulesV2FromHeight = prev })
}

func poolRules(t *testing.T) {
	t.Helper()
	prev := voteRulesV2FromHeight
	voteRulesV2FromHeight = func() uint64 { return 1 }
	t.Cleanup(func() { voteRulesV2FromHeight = prev })
}

// Majority rule (V1) path: 30 voters + sequencer; a clear lead is stable, a
// close vote keeps waiting, an invalid value never is.
func TestDecisionStableMajorityPath(t *testing.T) {
	majorityRules(t)
	auth := testFleet(t, 30, "seq")
	if !decisionStable(fleetVotes(24, 0), 30, 10, auth) {
		t.Fatal("24 YES of 30: want stable")
	}
	if decisionStable(fleetVotes(14, 10), 30, 10, auth) {
		t.Fatal("14/10 with 6 unseen: want not stable (close vote keeps waiting)")
	}
	bad := fleetVotes(24, 0)
	bad["v000"] = 2
	if decisionStable(bad, 30, 10, auth) {
		t.Fatal("invalid vote value: want not stable")
	}
}

// Fail closed on an unknown or inconsistent local count.
func TestDecisionStableFailClosed(t *testing.T) {
	majorityRules(t)
	auth := testFleet(t, 3, "seq")
	if decisionStable(map[string]int8{}, 0, 10, auth) {
		t.Fatal("expected = 0, no votes: want not stable")
	}
	if decisionStable(fleetVotes(2, 0), 0, 10, auth) {
		t.Fatal("expected = 0 with votes: want not stable")
	}
	if decisionStable(fleetVotes(3, 0), 2, 10, auth) {
		t.Fatal("expected < counted: want not stable")
	}
	if !decisionStable(fleetVotes(3, 0), 3, 10, auth) {
		t.Fatal("3 of 3 YES: want stable")
	}
}

// Two members with different local blocklists (local expected 30 vs 23)
// use the same fleet denominator and the same E, under both rules.
func TestDecisionStableSameEAcrossBlocklists(t *testing.T) {
	for _, rules := range []func(*testing.T){majorityRules, poolRules} {
		rules(t)
		auth := testFleet(t, 30, "seq")
		marginSettings = func() (int, int) { return 1, 13 }
		votes := fleetVotes(23, 0)
		stableA, eA := decisionStability(votes, 30, 10, auth) // no blocklist
		stableB, eB := decisionStability(votes, 23, 10, auth) // 7 blocked locally
		want := 4                                             // majority: ceil(13% of 30 voters)
		if voteRulesV2Active(10) {
			want = 5 // 2/3 rule: ceil(13% of the 31-member pool)
		}
		if eA != eB || eA != want {
			t.Fatalf("want the same E=%d on both members, got %d and %d", want, eA, eB)
		}
		if stableA != stableB {
			t.Fatalf("same votes, same fleet: want the same verdict, got %v and %v", stableA, stableB)
		}
	}
}

// Fleet source missing, erroring or empty: never stable.
func TestDecisionStableFleetUnavailable(t *testing.T) {
	majorityRules(t)
	auth := testFleet(t, 30, "seq")
	anchoredVotersForHeightFn = nil
	if decisionStable(fleetVotes(29, 0), 30, 10, auth) {
		t.Fatal("no pool source: want not stable")
	}
	anchoredVotersForHeightFn = func(uint64) (map[string]string, bool, error) { return nil, true, fmt.Errorf("pool unavailable") }
	if decisionStable(fleetVotes(29, 0), 30, 10, auth) {
		t.Fatal("pool source error: want not stable")
	}
	anchoredVotersForHeightFn = func(uint64) (map[string]string, bool, error) { return map[string]string{}, true, nil }
	if decisionStable(fleetVotes(29, 0), 30, 10, auth) {
		t.Fatal("empty fleet: want not stable")
	}
}

// Production with no known sequencer (Unknown): never stable.
func TestDecisionStableUnknownSequencer(t *testing.T) {
	majorityRules(t)
	auth := testFleet(t, 30, sequencerid.Unknown)
	if decisionStable(fleetVotes(29, 0), 30, 10, auth) {
		t.Fatal("sequencer Unknown: want not stable")
	}
}

// No sequencer known outside production (""): the whole fleet counts as
// possible voters (one more unseen), which is stricter, never looser.
func TestDecisionStableNoPinIsStricter(t *testing.T) {
	majorityRules(t)
	auth := testFleet(t, 31, "") // 30 voters + the (unidentified) sequencer
	if decisionStable(fleetVotes(13, 0), 31, 10, auth) {
		t.Fatal("no pin, 13 YES: want not stable (n=31, unseen 18, 13 > 19 false)")
	}
	ok, e := decisionStability(fleetVotes(24, 0), 31, 10, auth)
	if !ok || e != 1 {
		t.Fatalf("no pin, 24 YES of 31: want stable with E=1, got %v E=%d", ok, e)
	}
	// Compare with a known sequencer: the same votes are at least as stable.
	auth2 := testFleet(t, 30, "seq")
	for yes := 0; yes <= 30; yes++ {
		pinned := decisionStable(fleetVotes(yes, 0), 30, 10, auth2)
		anchoredVotersForHeightFn = func(uint64) (map[string]string, bool, error) { return auth, true, nil }
		sequencerForStability = func() string { return "" }
		unpinned := decisionStable(fleetVotes(yes, 0), 31, 10, auth)
		anchoredVotersForHeightFn = func(uint64) (map[string]string, bool, error) { return auth2, true, nil }
		sequencerForStability = func() string { return "seq" }
		if unpinned && !pinned {
			t.Fatalf("yes=%d: stable without a pin but not with one (must be stricter)", yes)
		}
	}
}

// A counted vote from outside the fleet pool, outside the authorized set or
// from the sequencer: never stable.
func TestDecisionStableVoteOutsideFleet(t *testing.T) {
	majorityRules(t)
	auth := testFleet(t, 30, "seq")
	votes := fleetVotes(24, 0)
	votes["stranger"] = 1
	if decisionStable(votes, 30, 10, auth) {
		t.Fatal("vote from outside the fleet: want not stable")
	}
	votes = fleetVotes(24, 0)
	authMinus := map[string]string{}
	for k, v := range auth {
		authMinus[k] = v
	}
	delete(authMinus, "v000")
	if decisionStable(votes, 30, 10, authMinus) {
		t.Fatal("vote from outside the authorized set: want not stable")
	}
	votes = fleetVotes(24, 0)
	votes["seq"] = 1
	if decisionStable(votes, 30, 10, auth) {
		t.Fatal("vote from the sequencer: want not stable")
	}
}

// The pool grows from 30 to 100 voters: E grows with it (10%), under both rules.
func TestDecisionStableEGrowsWithPool(t *testing.T) {
	for _, rules := range []func(*testing.T){majorityRules, poolRules} {
		rules(t)
		for _, c := range []struct{ n, wantE int }{{30, 3}, {50, 5}, {100, 10}} {
			auth := testFleet(t, c.n, "seq")
			marginSettings = func() (int, int) { return 1, 10 }
			_, e := decisionStability(fleetVotes(c.n, 0), c.n, 10, auth)
			// the 2/3 rule sizes E on the whole pool (incl. sequencer):
			// ceil(10% of 31/51/101) = 4/6/11
			want := c.wantE
			if voteRulesV2Active(10) {
				want = (10*(c.n+1) + 99) / 100
			}
			if e != want {
				t.Fatalf("pool %d: want E=%d, got %d", c.n, want, e)
			}
		}
	}
}

// 2/3-of-pool rule (V2): enough YES with margin is eligible, one less is not.
func TestDecisionStablePoolWithMargin(t *testing.T) {
	poolRules(t)
	auth := testFleet(t, 29, "seq")                     // pool 30 incl. sequencer: need 20
	marginSettings = func() (int, int) { return 1, 10 } // E = 3 -> 23 YES
	if !decisionStable(fleetVotes(23, 0), 29, 10, auth) {
		t.Fatal("23 YES of pool 30, E=3: want stable")
	}
	if decisionStable(fleetVotes(22, 0), 29, 10, auth) {
		t.Fatal("22 YES of pool 30, E=3: want not stable")
	}
}

// Percent off: the fixed E applies.
func TestDecisionStablePercentOff(t *testing.T) {
	majorityRules(t)
	auth := testFleet(t, 100, "seq")
	marginSettings = func() (int, int) { return 4, 0 }
	if _, e := decisionStability(fleetVotes(80, 0), 100, 10, auth); e != 4 {
		t.Fatalf("percent off: want fixed E=4, got %d", e)
	}
}

// Margin E: the decision must also survive up to E counted votes being
// removed later (a validator caught equivocating after its vote counted).
func TestStableMargin(t *testing.T) {
	if !stableMajority(24, 0, 6, 1) {
		t.Fatal("24 YES / 0 NO / 6 missing with E=1: want stable (24 > 7)")
	}
	if stableMajority(7, 0, 6, 1) {
		t.Fatal("7/0/6 with E=1: want not stable (7 > 7 is false)")
	}
	if !stableMajority(7, 0, 6, 0) {
		t.Fatal("7/0/6 with E=0: want stable")
	}
	if stablePool(20, 0, 30, 1) {
		t.Fatal("20 YES of need 20 with E=1: want not stable")
	}
	if !stablePool(21, 0, 30, 1) || !stablePool(20, 0, 30, 0) {
		t.Fatal("21 YES with E=1, or 20 YES with E=0: want stable")
	}
}

// Brute force with late removals: for every E in 0..2, stableMajority with
// margin E holds only if the decision is the same for every way the unseen
// votes arrive (or not) AND every removal of up to E counted votes (removed
// voters do not vote again).
func TestStableMarginBruteForce(t *testing.T) {
	decide := func(y, n int) bool { return y > n }
	for e := 0; e <= 2; e++ {
		for yes := 0; yes <= 10; yes++ {
			for no := 0; no <= 10; no++ {
				for u := 0; u <= 5; u++ {
					if !stableMajority(yes, no, u, e) {
						continue
					}
					first := decide(yes, no)
					for ry := 0; ry <= e && ry <= yes; ry++ {
						for rn := 0; ry+rn <= e && rn <= no; rn++ {
							for k := 0; k <= u; k++ {
								for j := 0; j+k <= u; j++ {
									if decide(yes-ry+k, no-rn+j) != first {
										t.Fatalf("E=%d: %d/%d/%d called stable but removing %d YES %d NO and adding %d YES %d NO flips it", e, yes, no, u, ry, rn, k, j)
									}
								}
							}
						}
					}
				}
			}
		}
	}
}

// Late equivocator: with E=1 a decision that was stable survives one counted
// YES being removed; with E=0 the same case can flip (the round may then fail,
// but two different certificates still need two 2/3 quorums of the committee).
func TestLateEquivocatorMargin(t *testing.T) {
	// 10 YES, 3 NO, 6 unseen: E=0 stable (7 > 6), E=1 not (7 > 7 false).
	if !stableMajority(10, 3, 6, 0) || stableMajority(10, 3, 6, 1) {
		t.Fatal("10/3/6: want stable with E=0 only")
	}
	// With E=0 it could flip: one YES removed + 6 unseen NO = 9 vs 9 -> reject.
	if (10 - 1) > (3 + 6) {
		t.Fatal("expected the E=0 case to flip after one removal")
	}
	// 11 YES, 3 NO, 6 unseen: stable with E=1 (8 > 7) and still accept after
	// one YES is removed and all 6 unseen vote NO (10 vs 9).
	if !stableMajority(11, 3, 6, 1) || (11-1) <= (3+6) {
		t.Fatal("11/3/6 with E=1: want stable and surviving one removal")
	}
}

// Review 2, point 2: E counted votes removed late are covered, E+1 are not.
// 2/3-of-pool rule, n = 30, need = 20.
func TestStableMarginMultipleLateEquivocators(t *testing.T) {
	// 21 YES: stable with E=1. Two late exclusions -> 19 < 20: the decision
	// would change, so E=1 only covers ONE late equivocator.
	if !stablePool(21, 0, 30, 1) {
		t.Fatal("21 YES, E=1: want stable")
	}
	if 21-2 >= 20 {
		t.Fatal("two removals from 21 should fall below need 20")
	}
	// E=2 needs 22 YES and survives two removals (20 >= 20).
	if stablePool(21, 0, 30, 2) || !stablePool(22, 0, 30, 2) || 22-2 < 20 {
		t.Fatal("E=2: want stable from 22 YES, surviving two removals")
	}
	// E=4 needs 24.
	if stablePool(23, 0, 30, 4) || !stablePool(24, 0, 30, 4) {
		t.Fatal("E=4: want stable from 24 YES")
	}
	// Majority rule: 24/0/6 needs margin; E=4 -> 24 > 10 still stable.
	if !stableMajority(24, 0, 6, 4) || stableMajority(10, 0, 6, 4) {
		t.Fatal("majority with E=4: 24/0/6 stable, 10/0/6 not")
	}
}

// Automatic E: max(fixed E, ceil(percent * n / 100)).
func TestScaledMargin(t *testing.T) {
	cases := []struct{ base, pct, n, want int }{
		{1, 0, 30, 1},    // off: fixed E
		{1, 10, 30, 3},   // 10% of 30
		{1, 10, 50, 5},   // 10% of 50
		{1, 10, 100, 10}, // 10% of 100
		{1, 10, 7, 1},    // ceil(0.7) = 1, not below the fixed E
		{4, 10, 30, 4},   // fixed E is a floor
		{1, 10, 31, 4},   // ceil(3.1) = 4
		{1, 150, 30, 30}, // capped at 100%
		{1, -5, 30, 1},   // negative percent: fixed E
		{-2, 0, 30, 0},   // negative E counts as 0
		{1, 10, 0, 1},    // unknown n: fixed E
	}
	for _, c := range cases {
		if got := scaledMargin(c.base, c.pct, c.n); got != c.want {
			t.Errorf("scaledMargin(base %d, %d%%, n %d) = %d, want %d", c.base, c.pct, c.n, got, c.want)
		}
	}
}

// With E scaled at 10%, the YES needed for early exit grows with the pool
// (2/3-of-pool rule): n=30 -> 23, n=50 -> 39, n=100 -> 77.
func TestScaledMarginPoolThresholds(t *testing.T) {
	for _, c := range []struct{ n, yesNeeded int }{{30, 23}, {50, 39}, {100, 77}} {
		e := scaledMargin(1, 10, c.n)
		if stablePool(c.yesNeeded-1, 0, c.n, e) || !stablePool(c.yesNeeded, 0, c.n, e) {
			t.Errorf("n=%d, E=%d: want stable from exactly %d YES", c.n, e, c.yesNeeded)
		}
	}
}

// The scaled E keeps its guarantee: for every pool size 3..60 and percent
// 0..34, a stable decision survives removal of any E counted YES votes.
func TestScaledMarginSurvivesRemovals(t *testing.T) {
	for n := 3; n <= 60; n++ {
		need := (2*n + 2) / 3
		for pct := 0; pct <= 34; pct++ {
			e := scaledMargin(1, pct, n)
			for yes := 0; yes <= n; yes++ {
				if stablePool(yes, 0, n, e) && yes-e < need {
					t.Fatalf("n=%d pct=%d E=%d yes=%d: stable but %d after removals < need %d", n, pct, e, yes, yes-e, need)
				}
			}
		}
	}
}

// T3: the height is not anchored (handled == false): not stable, whatever
// the votes, under both rules.
func TestDecisionStableNotAnchored(t *testing.T) {
	for _, rules := range []func(*testing.T){majorityRules, poolRules} {
		rules(t)
		auth := testFleet(t, 30, "seq")
		anchoredVotersForHeightFn = func(uint64) (map[string]string, bool, error) { return auth, false, nil }
		if decisionStable(fleetVotes(30, 0), 30, 10, auth) {
			t.Fatal("height not anchored: want not stable")
		}
	}
}

// T1: stable with the fleet count => stable with any smaller local count
// (a blocklist only shrinks n): the fleet-based check is never looser.
// Brute force over fleet sizes, local sizes, votes and percents, both rules.
func TestFleetStableImpliesLocalStable(t *testing.T) {
	for nF := 1; nF <= 36; nF++ {
		for nL := 1; nL <= nF; nL++ {
			for pct := 0; pct <= 34; pct += 2 {
				eF, eL := scaledMargin(1, pct, nF), scaledMargin(1, pct, nL)
				for yes := 0; yes <= nL; yes++ {
					for no := 0; yes+no <= nL; no++ {
						if stableMajority(yes, no, nF-yes-no, eF) && !stableMajority(yes, no, nL-yes-no, eL) {
							t.Fatalf("majority: nF=%d nL=%d pct=%d %d/%d stable on fleet, not on local", nF, nL, pct, yes, no)
						}
						if stablePool(yes, no, nF, eF) && !stablePool(yes, no, nL, eL) {
							t.Fatalf("pool: nF=%d nL=%d pct=%d %d/%d stable on fleet, not on local", nF, nL, pct, yes, no)
						}
					}
				}
			}
		}
	}
}

// T4: n = 30, E = 3 (10%, no pin so all 30 count under both rules): the same
// vote sets give the expected verdict under the majority rule and the 2/3 rule.
func TestSameVotesBothRulesN30E3(t *testing.T) {
	cases := []struct {
		yes, no         int
		majority, twoTh bool
	}{
		{23, 0, true, true},   // 23 > 7+3; 23 >= 20+3
		{22, 0, true, false},  // 22 > 8+3; 22 < 23
		{14, 0, false, false}, // 14 > 16+3 false
		{20, 9, true, false},  // 11 > 1+3; 20 < 23
		{2, 24, true, true},   // reject: 22 >= 4+3; 24 >= 23
		{15, 15, false, false},
	}
	for _, c := range cases {
		for _, rules := range []struct {
			set  func(*testing.T)
			want bool
		}{{majorityRules, c.majority}, {poolRules, c.twoTh}} {
			rules.set(t)
			auth := testFleet(t, 30, "")
			marginSettings = func() (int, int) { return 1, 10 }
			ok, e := decisionStability(fleetVotes(c.yes, c.no), 30, 10, auth)
			if e != 3 {
				t.Fatalf("%d/%d: want E=3, got %d", c.yes, c.no, e)
			}
			if ok != rules.want {
				t.Fatalf("%d/%d (2/3 rule %v): want stable=%v, got %v", c.yes, c.no, voteRulesV2Active(10), rules.want, ok)
			}
		}
	}
}
