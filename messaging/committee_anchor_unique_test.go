package messaging

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"gossipnode/Security"
	"gossipnode/config"
	seedcommittee "gossipnode/seednode/committee"
)

// anchorBlockAt is anchorBlockFor with a timestamp (set before the hash, as
// the proposer does).
func anchorBlockAtTime(t *testing.T, height, slot uint64, ts int64, snap *seedcommittee.CommitteeSnapshot) *config.ZKBlock {
	t.Helper()
	body, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	h := AnchorSnapshotHash(snap)
	b := &config.ZKBlock{BlockNumber: height, Slot: slot, Timestamp: ts, CommitteeSnapshotAnchor: string(body), CommitteeSnapshotHash: h[:]}
	b.ConsensusHash = Security.RecomputeBlockHashWithConsensusFields(b)
	return b
}

const hour = int64(3600)

// From the locking height an anchor carries the snapshot of its timestamp's
// epoch, or re-carries the previous one; any other valid snapshot (a newer
// epoch, or an older epoch that does not regress) is refused.
func TestCheckCommitteeAnchor_OneSnapshotPerAnchorFromLocking(t *testing.T) {
	env := withAnchoring(t, 860)
	prev := signedSnapshot(t, env.auth, 500, 29, 0)
	if err := RecordCommitteeAnchor(anchorBlockFor(t, 860, 900, prev)); err != nil {
		t.Fatal(err)
	}
	ts := 505*hour + 10 // epoch 505

	// Locking off: any non-regressing snapshot is fine (unchanged behaviour).
	if rej := checkCommitteeAnchor(anchorBlockAtTime(t, 880, 920, ts, signedSnapshot(t, env.auth, 503, 29, 0))); rej != nil {
		t.Fatalf("before locking the old rule applies: %+v", rej)
	}

	restore := SetLockingFromHeightForTest(1)
	t.Cleanup(func() { SetLockingFromHeightForTest(restore) })

	cases := []struct {
		name   string
		snap   *seedcommittee.CommitteeSnapshot
		reason string
	}{
		{"snapshot of the block's epoch", signedSnapshot(t, env.auth, 505, 29, 0), ""},
		{"previous anchor re-carried", prev, ""},
		{"older epoch, not regressing", signedSnapshot(t, env.auth, 503, 29, 0), "committee_anchor_not_unique"},
		{"newer epoch", signedSnapshot(t, env.auth, 506, 29, 0), "committee_anchor_not_unique"},
		{"previous epoch, other members", signedSnapshot(t, env.auth, 500, 28, 3), "committee_anchor_not_unique"},
	}
	for _, c := range cases {
		rej := checkCommitteeAnchor(anchorBlockAtTime(t, 880, 920, ts, c.snap))
		switch {
		case c.reason == "" && rej != nil:
			t.Errorf("%s: must be accepted, got %+v", c.name, rej)
		case c.reason != "" && (rej == nil || rej.reason != c.reason):
			t.Errorf("%s: want %s, got %+v", c.name, c.reason, rej)
		}
	}
}

func TestBuildCommitteeAnchor_FromLockingTakesOnlyTheBlocksEpoch(t *testing.T) {
	env := withAnchoring(t, 860)
	prev := signedSnapshot(t, env.auth, 500, 29, 0)
	if err := RecordCommitteeAnchor(anchorBlockFor(t, 860, 900, prev)); err != nil {
		t.Fatal(err)
	}
	restore := SetLockingFromHeightForTest(1)
	t.Cleanup(func() { SetLockingFromHeightForTest(restore) })
	ts := 505*hour + 10

	fresh := signedSnapshot(t, env.auth, 505, 30, 0)
	SetCommitteeAnchorSource(func(context.Context) (*seedcommittee.CommitteeSnapshot, error) { return fresh, nil })
	body, hash, err := BuildCommitteeAnchor(880, ts)
	if want := AnchorSnapshotHash(fresh); err != nil || string(hash) != string(want[:]) {
		t.Fatalf("the seed snapshot of the block's epoch must be carried (err=%v)", err)
	}
	blk := &config.ZKBlock{BlockNumber: 880, Timestamp: ts, CommitteeSnapshotAnchor: body, CommitteeSnapshotHash: hash}
	blk.ConsensusHash = Security.RecomputeBlockHashWithConsensusFields(blk)
	if rej := checkCommitteeAnchor(blk); rej != nil {
		t.Fatalf("a proposer-built anchor must pass the receiver check: %+v", rej)
	}

	wantPrev := AnchorSnapshotHash(prev)
	for name, src := range map[string]func(context.Context) (*seedcommittee.CommitteeSnapshot, error){
		"seed on the next epoch": func(context.Context) (*seedcommittee.CommitteeSnapshot, error) {
			return signedSnapshot(t, env.auth, 506, 30, 0), nil
		},
		"seed unreachable": func(context.Context) (*seedcommittee.CommitteeSnapshot, error) { return nil, errors.New("down") },
	} {
		SetCommitteeAnchorSource(src)
		if _, hash, err := BuildCommitteeAnchor(880, ts); err != nil || string(hash) != string(wantPrev[:]) {
			t.Fatalf("%s: must re-carry the previous pool (err=%v)", name, err)
		}
	}
}

func TestAnchorChoices(t *testing.T) {
	env := withAnchoring(t, 860)
	prev := signedSnapshot(t, env.auth, 500, 29, 0)
	fresh := signedSnapshot(t, env.auth, 505, 29, 0)
	mid := 505*hour + 600
	if got := anchorChoices(mid, fresh, prev); len(got) != 0 {
		t.Fatalf("a fresh snapshot mid-hour uses no choice, got %v", got)
	}
	if got := anchorChoices(mid, prev, prev); len(got) != 1 || got[0] != anchorChoiceRecarried {
		t.Fatalf("a re-carried snapshot must be noted, got %v", got)
	}
	if got := anchorChoices(505*hour+14, fresh, prev); len(got) != 1 || got[0] != anchorChoiceHourEdge {
		t.Fatalf("a timestamp 14 s after the hour must be noted, got %v", got)
	}
	if got := anchorChoices(505*hour+15, fresh, prev); len(got) != 0 {
		t.Fatalf("15 s after the hour is outside the drift, got %v", got)
	}
	if got := anchorChoices(505*hour+3, prev, prev); len(got) != 2 {
		t.Fatalf("both choices at once, got %v", got)
	}
}

// The rule starts at the vote-rules height when that comes before locking.
func TestAnchorUniqueActive_FromTheEarlierOfL1AndL2(t *testing.T) {
	prevVR := anchorVoteRulesFromHeight
	restore := SetLockingFromHeightForTest(0)
	t.Cleanup(func() { anchorVoteRulesFromHeight = prevVR; SetLockingFromHeightForTest(restore) })

	anchorVoteRulesFromHeight = func() uint64 { return 0 }
	if anchorUniqueActive(1 << 30) {
		t.Fatal("both off: inactive")
	}
	anchorVoteRulesFromHeight = func() uint64 { return 1000 }
	if anchorUniqueActive(999) || !anchorUniqueActive(1000) {
		t.Fatal("must start at the vote-rules height")
	}
	anchorVoteRulesFromHeight = func() uint64 { return 0 }
	SetLockingFromHeightForTest(2000)
	if anchorUniqueActive(1999) || !anchorUniqueActive(2000) {
		t.Fatal("must start at the locking height")
	}
	anchorVoteRulesFromHeight = func() uint64 { return 1500 }
	if !anchorUniqueActive(1500) {
		t.Fatal("the earlier of the two wins")
	}
}
