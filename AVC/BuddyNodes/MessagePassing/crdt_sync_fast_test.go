package MessagePassing

import (
	"encoding/json"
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
