package MessagePassing

import (
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"gossipnode/AVC/BuddyNodes/CRDTSync"
)

func sum(h uint64, block, hash string, votes, expected int) *CRDTSync.VoteSummary {
	return &CRDTSync.VoteSummary{Height: h, BlockHash: block, Votes: votes, Expected: expected, Hash: hash}
}

func testRule(start time.Time) earlyExitRule {
	return earlyExitRule{
		members:   []string{"m2", "m3"},
		start:     start,
		voterWait: 3 * time.Second,
		target:    syncTarget{BlockHash: "0xAB", Height: 10},
	}
}

// W3: the window closes early only when (A) all members reported, (B) every
// voter is in or the voter wait passed, and (C) every member's summary
// equals this member's own. Never on (A) alone.
func TestEarlyExitRule(t *testing.T) {
	t0 := time.Unix(1000, 0)
	r := testRule(t0)
	all := map[string]bool{"m2": true, "m3": true}
	local := sum(10, "0xab", "h1", 5, 5)
	same := map[string]*CRDTSync.VoteSummary{"m2": sum(10, "0xAB", "h1", 5, 5), "m3": sum(10, "0xab", "h1", 5, 5)}

	if c := r.check(t0, all, same, local); !c.holds() {
		t.Fatalf("all reported, all voters in, summaries equal: want exit, got %+v", c)
	}
	if c := r.check(t0, map[string]bool{"m2": true}, same, local); c.holds() {
		t.Fatal("a member that has not reported must hold the window open (A)")
	}
	if c := r.check(t0, all, nil, local); c.holds() {
		t.Fatal("all reported is not enough without matching summaries (never on A alone)")
	}
	diff := map[string]*CRDTSync.VoteSummary{"m2": same["m2"], "m3": sum(10, "0xab", "h2", 5, 5)}
	if c := r.check(t0, all, diff, local); c.holds() {
		t.Fatal("a member counting a different vote set must hold the window open (C)")
	}
	other := map[string]*CRDTSync.VoteSummary{"m2": same["m2"], "m3": sum(11, "0xab", "h1", 5, 5)}
	if c := r.check(t0, all, other, local); c.holds() {
		t.Fatal("a summary for another block must not count")
	}
	if c := r.check(t0, all, same, nil); c.holds() {
		t.Fatal("without this member's own summary the window must stay open")
	}

	// (B): a voter missing holds the window until the voter wait passes.
	partial := sum(10, "0xab", "h1", 4, 5)
	partialAll := map[string]*CRDTSync.VoteSummary{"m2": sum(10, "0xab", "h1", 4, 5), "m3": sum(10, "0xab", "h1", 4, 5)}
	if c := r.check(t0.Add(time.Second), all, partialAll, partial); c.holds() {
		t.Fatal("a missing voter must hold the window before the voter wait")
	}
	c := r.check(t0.Add(3*time.Second), all, partialAll, partial)
	if !c.holds() || !c.voterWaitPassed {
		t.Fatalf("after the voter wait missing voters are absent: want exit by voter wait, got %+v", c)
	}
}

// A window with no target block (an older caller) never exits early.
func TestEarlyExitRule_NoTarget(t *testing.T) {
	r := testRule(time.Unix(0, 0))
	r.target = syncTarget{}
	all := map[string]bool{"m2": true, "m3": true}
	s := sum(0, "", "h", 1, 1)
	if r.check(time.Unix(100, 0), all, map[string]*CRDTSync.VoteSummary{"m2": s, "m3": s}, s).holds() {
		t.Fatal("no target block: the early exit must not apply")
	}
}

// The tracker re-shares only keys that changed since they were last
// published, and nothing when nothing changed.
func TestDeltaTracker(t *testing.T) {
	first := map[string]json.RawMessage{"votes:10:0xab": json.RawMessage(`[1]`), "votes:9:0xaa": json.RawMessage(`[1]`)}
	tr := newDeltaTracker(first)
	if d := tr.delta(first); len(d) != 0 {
		t.Fatalf("nothing changed: delta %v", d)
	}
	next := map[string]json.RawMessage{"votes:10:0xab": json.RawMessage(`[1,2]`), "votes:9:0xaa": json.RawMessage(`[1]`), "votesig:10:0xab": json.RawMessage(`["s"]`)}
	d := tr.delta(next)
	if len(d) != 2 || d["votes:10:0xab"] == nil || d["votesig:10:0xab"] == nil {
		t.Fatalf("want the changed and the new key, got %v", d)
	}
	if d := tr.delta(next); len(d) != 0 {
		t.Fatalf("already published: delta %v", d)
	}
}

// With no settings loaded the window behaves as today: both switches off,
// a 20 s cap.
func TestLoadSyncSettings_Defaults(t *testing.T) {
	c := loadSyncSettings()
	if c.fast() || c.maxWait != 20*time.Second || c.grace != 300*time.Millisecond || c.voterWait != 20*time.Second {
		t.Fatalf("defaults changed: %+v", c)
	}
}

// vote_wait_enough (10% missing): with 13 of 14 voters counted (enough is
// 12), (B) holds after the enough grace instead of the voter wait; 11 of 14
// never does; still never without (A) and (C).
func TestEarlyExitRule_EnoughVotes(t *testing.T) {
	t0 := time.Unix(1000, 0)
	all := map[string]bool{"m2": true, "m3": true}
	local := sum(10, "0xab", "h1", 13, 14)
	same := map[string]*CRDTSync.VoteSummary{"m2": sum(10, "0xab", "h1", 13, 14), "m3": sum(10, "0xab", "h1", 13, 14)}

	off := testRule(t0)
	if c := off.check(t0.Add(time.Second), all, same, local); c.holds() {
		t.Fatal("off: 13 of 14 must wait for the voter wait")
	}
	r := testRule(t0)
	r.enough, r.enoughGrace, r.missingPct = true, 500*time.Millisecond, 10
	if c := r.check(t0.Add(400*time.Millisecond), all, same, local); c.holds() {
		t.Fatal("on: before the enough grace the window stays open")
	}
	c := r.check(t0.Add(500*time.Millisecond), all, same, local)
	if !c.holds() || !c.enoughIn || c.voterWaitPassed {
		t.Fatalf("on: 13 of 14 after the grace: want exit by enough, got %+v", c)
	}
	few := sum(10, "0xab", "h1", 11, 14)
	fewSame := map[string]*CRDTSync.VoteSummary{"m2": sum(10, "0xab", "h1", 11, 14), "m3": sum(10, "0xab", "h1", 11, 14)}
	if c := r.check(t0.Add(time.Second), all, fewSame, few); c.holds() {
		t.Fatal("on: 11 of 14 is below enough (12)")
	}
	diff := map[string]*CRDTSync.VoteSummary{"m2": same["m2"], "m3": sum(10, "0xab", "h2", 13, 14)}
	if c := r.check(t0.Add(time.Second), all, diff, local); c.holds() {
		t.Fatal("on: members with different vote sets must still hold the window open (C)")
	}
	if c := r.check(t0.Add(time.Second), map[string]bool{"m2": true}, same, local); c.holds() {
		t.Fatal("on: a member that has not reported must still hold the window open (A)")
	}
}

// quorumRule is a 15-member window (this member + 14 others) with the
// quorum rule on.
func quorumRule(start time.Time) (earlyExitRule, []string) {
	others := make([]string, 0, 14)
	for i := 2; i <= 15; i++ {
		others = append(others, fmt.Sprintf("peer%02d", i))
	}
	return earlyExitRule{
		members:    others,
		start:      start,
		voterWait:  3 * time.Second,
		target:     syncTarget{BlockHash: "0xAB", Height: 10},
		quorumExit: true,
		self:       "me",
		round:      roundOf(append([]string{"me"}, others...), "0xc1"),
	}, others
}

// roundOf is a known, current round whose drawn committee is ids.
func roundOf(ids []string, consensusHash string) func() (roundCtx, bool) {
	m := map[string]bool{}
	for _, id := range ids {
		m[id] = true
	}
	rc := roundCtx{Height: 10, BlockHash: "0xab", ConsensusHash: consensusHash, Period: 0, Members: m}
	return func() (roundCtx, bool) { return rc, true }
}

// matching returns reports and summaries where the first n others match
// local and the rest are silent.
func matching(others []string, n int, local *CRDTSync.VoteSummary) (map[string]bool, map[string]*CRDTSync.VoteSummary) {
	rep := map[string]bool{}
	sums := map[string]*CRDTSync.VoteSummary{}
	for i, m := range others {
		if i < n {
			rep[m] = true
			s := *local
			sums[m] = &s
		}
	}
	return rep, sums
}

func TestQuorumEarlyExit(t *testing.T) {
	t0 := time.Unix(1000, 0)
	r, others := quorumRule(t0)
	local := &CRDTSync.VoteSummary{Height: 10, BlockHash: "0xab", Votes: 24, Expected: 30, Hash: "h", Stable: true, ConsensusHash: "0xc1"}
	afterWait := t0.Add(4 * time.Second) // (B) by the voter wait

	// k = 15, need = 10: this member + 9 others.
	rep, sums := matching(others, 9, local)
	if c := r.check(afterWait, rep, sums, local); !c.holds() || c.exitBy() != "quorum" || c.quorumNeed != 10 || c.quorumMatch != 10 {
		t.Fatalf("10 of 15 matching, stable, voters done: want quorum exit, got %+v", c)
	}
	rep, sums = matching(others, 8, local)
	if c := r.check(afterWait, rep, sums, local); c.holds() {
		t.Fatalf("9 of 15 matching: want no exit, got %+v", c)
	}
	// 1, 2 and 5 silent members (14, 13 and 10 matching including self).
	for _, silent := range []int{1, 2, 5} {
		rep, sums = matching(others, 14-silent, local)
		if c := r.check(afterWait, rep, sums, local); !c.holds() {
			t.Fatalf("%d silent members: want exit, got %+v", silent, c)
		}
	}
	// Close vote: not stable -> the quorum rule does not fire (one member
	// silent, so today's all-members rule does not either).
	close := *local
	close.Stable = false
	rep, sums = matching(others, 13, &close)
	if c := r.check(afterWait, rep, sums, &close); c.holds() {
		t.Fatalf("decision not stable: want no exit, got %+v", c)
	}
	// (B) not met: before the voter wait, with votes missing -> no exit.
	rep, sums = matching(others, 14, local)
	if c := r.check(t0.Add(time.Second), rep, sums, local); c.holds() {
		t.Fatalf("voters not done: want no exit, got %+v", c)
	}
	// Split: 7 others with hash X (= local), 7 with hash Y -> 8 vs 7, neither 10.
	rep, sums = matching(others, 7, local)
	for _, m := range others[7:] {
		rep[m] = true
		sums[m] = &CRDTSync.VoteSummary{Height: 10, BlockHash: "0xab", Votes: 24, Expected: 30, Hash: "other"}
	}
	if c := r.check(afterWait, rep, sums, local); c.holds() {
		t.Fatalf("split summaries: want no exit, got %+v", c)
	}
	// Summaries for an old height or another block do not count.
	rep, sums = matching(others, 9, local)
	sums[others[0]] = &CRDTSync.VoteSummary{Height: 9, BlockHash: "0xab", Votes: 24, Expected: 30, Hash: "h"}
	if c := r.check(afterWait, rep, sums, local); c.holds() {
		t.Fatalf("old-height summary counted: got %+v", c)
	}
	rep, sums = matching(others, 9, local)
	sums[others[0]] = &CRDTSync.VoteSummary{Height: 10, BlockHash: "0xcd", Votes: 24, Expected: 30, Hash: "h"}
	if c := r.check(afterWait, rep, sums, local); c.holds() {
		t.Fatalf("other-block summary counted: got %+v", c)
	}
	// A summary from a member that has not reported does not count.
	rep, sums = matching(others, 9, local)
	delete(rep, others[0])
	if c := r.check(afterWait, rep, sums, local); c.holds() {
		t.Fatalf("unreported member counted: got %+v", c)
	}
	// Self listed among the members is counted once.
	r2 := r
	r2.members = append(append([]string{}, others...), "me")
	rep, sums = matching(others, 8, local)
	rep["me"] = true
	s := *local
	sums["me"] = &s
	if c := r2.check(afterWait, rep, sums, local); c.holds() || c.quorumMatch != 9 || c.quorumNeed != 10 {
		t.Fatalf("self counted twice: got %+v", c)
	}
	// Quorum rule off: identical to today's rule (needs all members).
	r3 := r
	r3.quorumExit = false
	rep, sums = matching(others, 13, local)
	if c := r3.check(afterWait, rep, sums, local); c.holds() || c.byQuorum {
		t.Fatalf("quorum off with a silent member: want no exit, got %+v", c)
	}
	rep, sums = matching(others, 14, local)
	if c := r3.check(afterWait, rep, sums, local); !c.holds() || c.exitBy() != "all" {
		t.Fatalf("quorum off, all matching: want today's exit, got %+v", c)
	}
}

// Duplicate member IDs in the committee list count once, for k and for the
// matches.
func TestQuorumEarlyExitDuplicateMembers(t *testing.T) {
	t0 := time.Unix(1000, 0)
	r, others := quorumRule(t0)
	local := &CRDTSync.VoteSummary{Height: 10, BlockHash: "0xab", Votes: 24, Expected: 30, Hash: "h", Stable: true, ConsensusHash: "0xc1"}
	afterWait := t0.Add(4 * time.Second)
	dup := append(append([]string{}, others...), others[:8]...) // 8 listed twice
	r.members = dup
	rep, sums := matching(others, 8, local) // self + 8 = 9 of 15
	c := r.check(afterWait, rep, sums, local)
	if c.quorumNeed != 10 || c.quorumMatch != 9 || c.holds() {
		t.Fatalf("duplicates inflated the count: got %+v", c)
	}
}

// A late summary from an earlier period of the same block counts only when it
// describes exactly the same votes (same height, block hash and vote-set
// Hash); a different vote set from that period never counts.
func TestQuorumEarlyExitEarlierPeriodSummary(t *testing.T) {
	t0 := time.Unix(1000, 0)
	r, others := quorumRule(t0)
	local := &CRDTSync.VoteSummary{Height: 10, BlockHash: "0xab", Votes: 24, Expected: 30, Hash: "h", Stable: true, ConsensusHash: "0xc1"}
	afterWait := t0.Add(4 * time.Second)
	rep, sums := matching(others, 9, local)
	sums[others[0]] = &CRDTSync.VoteSummary{Height: 10, BlockHash: "0xab", Votes: 22, Expected: 30, Hash: "earlier"}
	if c := r.check(afterWait, rep, sums, local); c.holds() || c.quorumMatch != 9 {
		t.Fatalf("earlier-period summary with other votes counted: got %+v", c)
	}
	rep, sums = matching(others, 9, local) // identical vote set: same votes, harmless
	if c := r.check(afterWait, rep, sums, local); !c.holds() || c.quorumMatch != 10 {
		t.Fatalf("identical summary not counted: got %+v", c)
	}
}

// Fix 1: the 2/3 threshold comes from the drawn committee size, not from the
// member list this node knows; an unknown size disables the quorum exit.
func TestQuorumThresholdFromDrawnCommittee(t *testing.T) {
	t0 := time.Unix(1000, 0)
	afterWait := t0.Add(4 * time.Second)
	local := &CRDTSync.VoteSummary{Height: 10, BlockHash: "0xab", Votes: 24, Expected: 30, Hash: "h", Stable: true, ConsensusHash: "0xc1"}
	r, others := quorumRule(t0)
	r.members = others[:11] // this node knows only 12 of the 15 (itself + 11)

	rep, sums := matching(r.members, 7, local) // self + 7 = 8
	if c := r.check(afterWait, rep, sums, local); c.holds() || c.quorumNeed != 10 {
		t.Fatalf("committee 15, 12 known, 8 matching: want no exit with need 10, got %+v", c)
	}
	rep, sums = matching(r.members, 9, local) // self + 9 = 10
	if c := r.check(afterWait, rep, sums, local); !c.holds() {
		t.Fatalf("committee 15, 10 matching: want exit, got %+v", c)
	}
	// Round unknown (block not known locally) or nil: never close by quorum.
	r.round = func() (roundCtx, bool) { return roundCtx{}, false }
	if c := r.check(afterWait, rep, sums, local); c.holds() {
		t.Fatalf("unknown round: want no quorum exit, got %+v", c)
	}
	r.round = nil
	if c := r.check(afterWait, rep, sums, local); c.holds() {
		t.Fatalf("nil round: want no quorum exit, got %+v", c)
	}
}

// Fix 2: when the grace timer fires, the rule is checked again; if the
// decision became unstable during the grace, the window stays open (here: to
// the cap).
func TestQuorumGraceRecheck(t *testing.T) {
	r, others := quorumRule(time.Now())
	r.start = time.Now().Add(-4 * time.Second) // voter wait already passed
	local := &CRDTSync.VoteSummary{Height: 10, BlockHash: "0xab", Votes: 24, Expected: 30, Hash: "h", Stable: true, ConsensusHash: "0xc1"}
	rep, sums := matching(others, 12, local) // 13 of 15, two silent
	var mu sync.Mutex
	calls := 0
	w := &fastWindow{
		cfg:          syncSettings{earlyExit: true, quorumExit: true, maxWait: 1500 * time.Millisecond, grace: 300 * time.Millisecond},
		target:       r.target,
		rule:         r,
		peers:        syncPeerState{mu: &mu, reported: rep, summaries: sums},
		syncMessages: make(chan CRDTSync.Message),
		local:        local,
	}
	w.refreshHook = func() {
		calls++
		if calls >= 2 { // after the grace was armed: decision no longer stable
			u := *local
			u.Stable = false
			w.local = &u
		}
	}
	res := w.run()
	if res.early {
		t.Fatalf("decision became unstable during the grace: want no early close, got %+v", res)
	}

	// Control: nothing changes during the grace -> closes early by quorum.
	r2, others2 := quorumRule(time.Now())
	r2.start = time.Now().Add(-4 * time.Second)
	rep2, sums2 := matching(others2, 12, local)
	w2 := &fastWindow{
		cfg:          syncSettings{earlyExit: true, quorumExit: true, maxWait: 1500 * time.Millisecond, grace: 300 * time.Millisecond},
		target:       r2.target,
		rule:         r2,
		peers:        syncPeerState{mu: &mu, reported: rep2, summaries: sums2},
		syncMessages: make(chan CRDTSync.Message),
		local:        local,
		refreshHook:  func() {},
	}
	if res2 := w2.run(); !res2.early || res2.last.exitBy() != "quorum" {
		t.Fatalf("stable throughout: want early quorum close, got %+v", res2)
	}
}

// Review 2, point 3: an authenticated reporter that is not in the round's
// drawn committee never counts; an unknown committee, or this member not
// being in it, disables the quorum exit.
func TestQuorumCountsOnlyDrawnCommittee(t *testing.T) {
	t0 := time.Unix(1000, 0)
	afterWait := t0.Add(4 * time.Second)
	local := &CRDTSync.VoteSummary{Height: 10, BlockHash: "0xab", Votes: 24, Expected: 30, Hash: "h", Stable: true, ConsensusHash: "0xc1"}
	r, others := quorumRule(t0)
	// Drawn committee: me + the first 14 others, but the local buddy list
	// also holds a stale peer that is not in it.
	r.members = append(append([]string{}, others...), "stale")
	rep, sums := matching(others, 8, local) // me + 8 real = 9
	rep["stale"] = true
	s := *local
	sums["stale"] = &s
	if c := r.check(afterWait, rep, sums, local); c.holds() || c.quorumMatch != 9 {
		t.Fatalf("stale non-member counted toward the quorum: got %+v", c)
	}
	rep, sums = matching(others, 9, local) // me + 9 real = 10
	if c := r.check(afterWait, rep, sums, local); !c.holds() {
		t.Fatalf("10 real members matching: want exit, got %+v", c)
	}
	// Committee unknown -> no quorum exit.
	r.round = func() (roundCtx, bool) { return roundCtx{}, false }
	if c := r.check(afterWait, rep, sums, local); c.holds() {
		t.Fatalf("unknown committee: want no quorum exit, got %+v", c)
	}
	// This member not in the drawn committee -> no quorum exit.
	r.round = roundOf(others, "0xc1")
	if c := r.check(afterWait, rep, sums, local); c.holds() {
		t.Fatalf("self not in committee: want no quorum exit, got %+v", c)
	}
}

// Review 2, point 4: a summary from an earlier period of the same block (same
// height, block hash and even vote set, but another consensus hash: the
// committee may have changed) never counts. Older nodes send no consensus
// hash: not counted either (mixed fleet runs as today).
func TestQuorumOldPeriodAndOldBinarySummaries(t *testing.T) {
	t0 := time.Unix(1000, 0)
	afterWait := t0.Add(4 * time.Second)
	local := &CRDTSync.VoteSummary{Height: 10, BlockHash: "0xab", Votes: 24, Expected: 30, Hash: "h", Stable: true, ConsensusHash: "0xc2"}
	r, others := quorumRule(t0)
	r.round = roundOf(append([]string{"me"}, others...), "0xc2") // current round: period 2
	rep, sums := matching(others, 9, local)                      // me + 9 = 10
	old := *local
	old.ConsensusHash = "0xc1" // previous period, previous committee
	sums[others[0]] = &old
	if c := r.check(afterWait, rep, sums, local); c.holds() || c.quorumMatch != 9 {
		t.Fatalf("old-period summary counted: got %+v", c)
	}
	rep, sums = matching(others, 9, local)
	legacy := *local
	legacy.ConsensusHash = "" // older binary
	sums[others[0]] = &legacy
	if c := r.check(afterWait, rep, sums, local); c.holds() {
		t.Fatalf("summary without consensus hash counted: got %+v", c)
	}
	// This member itself without a consensus hash (block not known): no quorum exit.
	unbound := *local
	unbound.ConsensusHash = ""
	rep, sums = matching(others, 14, &unbound)
	delete(rep, others[13]) // one silent, so today's all-rule cannot close
	if c := r.check(afterWait, rep, sums, &unbound); c.holds() {
		t.Fatalf("unbound local summary: want no quorum exit, got %+v", c)
	}
}

// Review 2: the vote set itself changes during the grace (a late vote arrives
// here, so this member's summary hash no longer matches the others) -> stays open.
func TestQuorumGraceVoteSetChanges(t *testing.T) {
	r, others := quorumRule(time.Now())
	r.start = time.Now().Add(-4 * time.Second)
	local := &CRDTSync.VoteSummary{Height: 10, BlockHash: "0xab", Votes: 24, Expected: 30, Hash: "h", Stable: true, ConsensusHash: "0xc1"}
	rep, sums := matching(others, 12, local)
	var mu sync.Mutex
	calls := 0
	w := &fastWindow{
		cfg:          syncSettings{earlyExit: true, quorumExit: true, maxWait: 1500 * time.Millisecond, grace: 300 * time.Millisecond},
		target:       r.target,
		rule:         r,
		peers:        syncPeerState{mu: &mu, reported: rep, summaries: sums},
		syncMessages: make(chan CRDTSync.Message),
		local:        local,
	}
	w.refreshHook = func() {
		calls++
		if calls >= 2 {
			u := *local
			u.Votes, u.Hash = 25, "h-with-late-vote"
			w.local = &u
		}
	}
	if res := w.run(); res.early {
		t.Fatalf("vote set changed during the grace: want no early close, got %+v", res)
	}
}

// Review 2, point 5: with the quorum rule off, the grace path is exactly the
// old one: no re-check (a change during the grace does not reopen the window).
func TestQuorumOffGraceUnchanged(t *testing.T) {
	r, others := quorumRule(time.Now())
	r.start = time.Now().Add(-4 * time.Second)
	r.quorumExit = false
	local := &CRDTSync.VoteSummary{Height: 10, BlockHash: "0xab", Votes: 24, Expected: 30, Hash: "h", Stable: true, ConsensusHash: "0xc1"}
	rep, sums := matching(others, 14, local) // everyone: today's rule holds
	var mu sync.Mutex
	calls := 0
	w := &fastWindow{
		cfg:          syncSettings{earlyExit: true, quorumExit: false, maxWait: 1500 * time.Millisecond, grace: 300 * time.Millisecond},
		target:       r.target,
		rule:         r,
		peers:        syncPeerState{mu: &mu, reported: rep, summaries: sums},
		syncMessages: make(chan CRDTSync.Message),
		local:        local,
	}
	w.refreshHook = func() {
		calls++
		if calls >= 2 {
			u := *local
			u.Hash = "changed"
			w.local = &u
		}
	}
	if res := w.run(); !res.early {
		t.Fatalf("quorum off: want today's early close without a re-check, got %+v", res)
	}
}

// Review 3, point 1: only identities seated by SelectCommittee count. A peer
// that is authorized (could be seated) but was NOT drawn this round, even if
// it sits in this node's buddy list and sends a matching, signed summary,
// does not count; K is the drawn committee size.
func TestQuorumOnlySeatedIdentities(t *testing.T) {
	t0 := time.Unix(1000, 0)
	afterWait := t0.Add(4 * time.Second)
	local := &CRDTSync.VoteSummary{Height: 10, BlockHash: "0xab", Votes: 24, Expected: 30, Hash: "h", Stable: true, ConsensusHash: "0xc1"}
	r, others := quorumRule(t0)
	// Drawn: me + others[0..13] (15). The buddy list also holds "v20", an
	// authorized validator not drawn this round.
	r.members = append(append([]string{}, others...), "v20")
	rep, sums := matching(others, 8, local) // me + 8 seated = 9
	rep["v20"] = true
	s := *local
	sums["v20"] = &s
	c := r.check(afterWait, rep, sums, local)
	if c.holds() || c.quorumMatch != 9 || c.quorumNeed != 10 {
		t.Fatalf("unseated validator counted: got %+v", c)
	}
}

// The window is pinned to the round it first resolved. The committee is
// resolved ONCE; later checks only compare consensus hash + period. A
// re-proposal (new period) marks the window changed for good.
func TestPinnedRoundChange(t *testing.T) {
	pinCtx := roundCtx{Height: 10, BlockHash: "0xab", ConsensusHash: "0xc1", Period: 1, Members: map[string]bool{"me": true, "a": true, "b": true}}
	resolves := 0
	resolve := func() (roundCtx, bool) { resolves++; return pinCtx, true }
	hash, period := "0xc1", uint64(1)
	current := func() (string, uint64, bool) { return hash, period, true }
	pin := pinnedRoundWith(resolve, current)
	if rc, ok := pin(); !ok || rc.ConsensusHash != "0xc1" {
		t.Fatalf("first call: want pinned 0xc1, got %+v %v", rc, ok)
	}
	for i := 0; i < 5; i++ {
		if _, ok := pin(); !ok {
			t.Fatal("same round: want still current")
		}
	}
	if resolves != 1 {
		t.Fatalf("committee must be resolved once per window, resolved %d times", resolves)
	}
	hash, period = "0xc2", 2 // re-proposed in period 2
	if rc, ok := pin(); ok || rc.ConsensusHash != "0xc1" {
		t.Fatalf("round changed: want not current (pinned 0xc1), got %+v %v", rc, ok)
	}
	hash, period = "0xc1", 1 // even if it flips back
	if _, ok := pin(); ok {
		t.Fatal("once changed, the window must stay off the quorum path")
	}
	// Same hash but another period, or block gone from the cache: changed.
	for _, c := range []struct {
		h  string
		p  uint64
		ok bool
	}{{"0xc1", 2, true}, {"", 0, false}} {
		hash2, period2, ok2 := c.h, c.p, c.ok
		pinX := pinnedRoundWith(resolve, func() (string, uint64, bool) { return hash2, period2, ok2 })
		pinX() // pins (resolve)
		if _, ok := pinX(); ok {
			t.Fatalf("proposal now %q/%d/%v: want not current", c.h, c.p, c.ok)
		}
	}
	// Unknown before the first pin: not current, and retried later.
	unknown := true
	pin2 := pinnedRoundWith(func() (roundCtx, bool) {
		if unknown {
			return roundCtx{}, false
		}
		return pinCtx, true
	}, current)
	if _, ok := pin2(); ok {
		t.Fatal("unknown round: want not current")
	}
	unknown = false
	if _, ok := pin2(); !ok {
		t.Fatal("round known later: want pinned and current")
	}
}

// T2: the block is re-proposed (new period, same block) in the middle of a
// window that already had a full quorum: the window does not close by quorum.
func TestQuorumReproposalMidWindow(t *testing.T) {
	t0 := time.Unix(1000, 0)
	afterWait := t0.Add(4 * time.Second)
	r, others := quorumRule(t0)
	members := map[string]bool{"me": true}
	for _, o := range others {
		members[o] = true
	}
	hash, period := "0xc1", uint64(0)
	r.round = pinnedRoundWith(
		func() (roundCtx, bool) {
			return roundCtx{Height: 10, BlockHash: "0xab", ConsensusHash: "0xc1", Period: 0, Members: members}, true
		},
		func() (string, uint64, bool) { return hash, period, true })
	local := &CRDTSync.VoteSummary{Height: 10, BlockHash: "0xab", Votes: 24, Expected: 30, Hash: "h", Stable: true, ConsensusHash: "0xc1"}
	rep, sums := matching(others, 13, local) // 14 of 15 match, one silent
	if c := r.check(afterWait, rep, sums, local); !c.holds() || c.exitBy() != "quorum" {
		t.Fatalf("before the re-proposal: want a quorum exit, got %+v", c)
	}
	hash, period = "0xc9", 1 // re-proposed in period 1 mid-window
	if c := r.check(afterWait, rep, sums, local); c.holds() {
		t.Fatalf("after the re-proposal: want no quorum exit, got %+v", c)
	}
}

// R3: the local summary takes the PINNED consensus hash; once the round
// changed (or before a pin) it carries "" and cannot open a quorum exit.
func TestPinnedConsensusHash(t *testing.T) {
	if got := pinnedConsensusHash(nil); got != "" {
		t.Fatalf("no round: want \"\", got %q", got)
	}
	hash, period := "0xc1", uint64(0)
	round := pinnedRoundWith(
		func() (roundCtx, bool) {
			return roundCtx{ConsensusHash: "0xc1", Members: map[string]bool{"me": true}}, true
		},
		func() (string, uint64, bool) { return hash, period, true })
	if got := pinnedConsensusHash(round); got != "0xc1" {
		t.Fatalf("pinned: want 0xc1, got %q", got)
	}
	hash = "0xc2" // the cache now holds another proposal
	if got := pinnedConsensusHash(round); got != "" {
		t.Fatalf("cache differs from the pin: want \"\" (no quorum exit), got %q", got)
	}
}

// Review 3, point 2 at rule level: a window whose round changed does not
// close by quorum even with 14 matching members of the new round.
func TestQuorumRoundChangedNoExit(t *testing.T) {
	t0 := time.Unix(1000, 0)
	afterWait := t0.Add(4 * time.Second)
	r, others := quorumRule(t0)
	members := map[string]bool{"me": true}
	for _, o := range others {
		members[o] = true
	}
	r.round = func() (roundCtx, bool) {
		return roundCtx{Height: 10, BlockHash: "0xab", ConsensusHash: "0xc1", Members: members}, false
	}
	local := &CRDTSync.VoteSummary{Height: 10, BlockHash: "0xab", Votes: 24, Expected: 30, Hash: "h", Stable: true, ConsensusHash: "0xc1"}
	rep, sums := matching(others, 13, local)
	if c := r.check(afterWait, rep, sums, local); c.holds() {
		t.Fatalf("changed round: want no quorum exit, got %+v", c)
	}
	// Local summary bound to another round than the pinned one: no exit.
	r.round = roundOf(append([]string{"me"}, others...), "0xc1")
	moved := *local
	moved.ConsensusHash = "0xc2"
	rep, sums = matching(others, 13, &moved)
	if c := r.check(afterWait, rep, sums, &moved); c.holds() {
		t.Fatalf("local summary for another round: want no quorum exit, got %+v", c)
	}
}

// Review 3, point 3: only the round changes during the grace (no vote-data
// change) -> the re-check at grace end sees it and the window stays open.
func TestQuorumGraceRoundChangesOnly(t *testing.T) {
	r, others := quorumRule(time.Now())
	r.start = time.Now().Add(-4 * time.Second)
	members := map[string]bool{"me": true}
	for _, o := range others {
		members[o] = true
	}
	var mu sync.Mutex
	current := true
	r.round = func() (roundCtx, bool) {
		mu.Lock()
		defer mu.Unlock()
		return roundCtx{Height: 10, BlockHash: "0xab", ConsensusHash: "0xc1", Members: members}, current
	}
	local := &CRDTSync.VoteSummary{Height: 10, BlockHash: "0xab", Votes: 24, Expected: 30, Hash: "h", Stable: true, ConsensusHash: "0xc1"}
	rep, sums := matching(others, 12, local)
	calls := 0
	var pmu sync.Mutex
	w := &fastWindow{
		cfg:          syncSettings{earlyExit: true, quorumExit: true, maxWait: 1500 * time.Millisecond, grace: 300 * time.Millisecond},
		target:       r.target,
		rule:         r,
		peers:        syncPeerState{mu: &pmu, reported: rep, summaries: sums},
		syncMessages: make(chan CRDTSync.Message),
		local:        local,
	}
	w.refreshHook = func() {
		calls++
		if calls >= 2 { // the vote data does not change; only the round does
			mu.Lock()
			current = false
			mu.Unlock()
		}
	}
	if res := w.run(); res.early {
		t.Fatalf("round changed during the grace: want no early close, got %+v", res)
	}
}
