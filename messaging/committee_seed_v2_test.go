package messaging

import (
	"errors"
	"reflect"
	"testing"

	"gossipnode/config"

	"github.com/JupiterMetaLabs/avc/committee"
)

// seedV2Env: committee v2 over an anchored pool of 29 at height 890 (period
// 44), with seed v2 active from 880 and this node the pinned sequencer.
func seedV2Env(t *testing.T) map[string]string {
	t.Helper()
	enableV2(t)
	env := withAnchoring(t, 860)
	anchored := signedSnapshot(t, env.auth, 500, 29, 100)
	if err := RecordCommitteeAnchor(anchorBlockFor(t, 860, 900, anchored)); err != nil {
		t.Fatal(err)
	}
	env.setTip(889)
	withPi(t, 880)
	pool := map[string]string{}
	for _, e := range anchored.Entries {
		pool[e.PeerID] = normalizeBLSPub(e.BLSPub)
	}
	return pool
}

func seatsFor(t *testing.T, rc RoundContext) []string {
	t.Helper()
	m, err := SelectCommittee(rc)
	if err != nil {
		t.Fatalf("SelectCommittee(h=%d p=%d): %v", rc.Height, rc.Period, err)
	}
	return ids(m)
}

// From seed_v2_from_height the committee is the draw from seed v2 with the
// block's pi, whatever the parent hash.
func TestSeedV2_CommitteeIsTheV2DrawAndIgnoresTheParent(t *testing.T) {
	pool := seedV2Env(t)
	pi, err := SignCommitteePi(890, 3)
	if err != nil {
		t.Fatal(err)
	}
	rc := RoundContext{SelectionPeriod: 44, EntropyEpoch: 17, PrevHash: []byte("parent-a"), Height: 890, Period: 3, Pi: pi}
	got := seatsFor(t, rc)

	src, _ := SeedSourceFor(rc.EntropyEpoch)
	seed, err := committee.DeriveSeedV2(src, committee.SeedInputV2{EntropyEpoch: 17, Pi: pi, Height: 890, Draw: 0})
	if err != nil {
		t.Fatal(err)
	}
	want, err := committee.CommitteeFor(seed, snapshotFromEligible(44, pool), committeeSizeLimit())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, ids(want)) {
		t.Fatalf("seats are not the seed v2 draw:\n got %v\nwant %v", got, ids(want))
	}

	rc.PrevHash = []byte("parent-b")
	if !reflect.DeepEqual(seatsFor(t, rc), got) {
		t.Fatal("under seed v2 the parent hash must not change the committee")
	}
}

// Band draw: periods of one band seat the same committee; the next band
// re-draws (with a fresh pi).
func TestSeedV2_BandKeepsTheCommitteeForTenPeriods(t *testing.T) {
	seedV2Env(t)
	rc := func(p uint64) RoundContext {
		pi, err := SignCommitteePi(890, p)
		if err != nil {
			t.Fatal(err)
		}
		return RoundContext{SelectionPeriod: 44, EntropyEpoch: 17, Height: 890, Period: p, Pi: pi}
	}
	band0 := seatsFor(t, rc(0))
	if !reflect.DeepEqual(seatsFor(t, rc(9)), band0) {
		t.Fatal("periods 0 and 9 share a band and must seat the same committee")
	}
	if reflect.DeepEqual(seatsFor(t, rc(10)), band0) {
		t.Fatal("period 10 starts a new band and must re-draw")
	}
}

// Fails closed: a bad pi, or no pi this node has verified for the round.
func TestSeedV2_FailsClosedWithoutAValidPi(t *testing.T) {
	seedV2Env(t)
	pi, _ := SignCommitteePi(890, 0)
	resetPiStoreForTest()

	if _, err := SelectCommittee(RoundContext{SelectionPeriod: 44, EntropyEpoch: 17, Height: 890}); !errors.Is(err, ErrNoCommitteePi) {
		t.Fatalf("no pi must fail closed with ErrNoCommitteePi, got %v", err)
	}
	bad := append([]byte(nil), pi...)
	bad[5] ^= 1
	if _, err := SelectCommittee(RoundContext{SelectionPeriod: 44, EntropyEpoch: 17, Height: 890, Pi: bad}); err == nil {
		t.Fatal("a bad pi must not seat a committee")
	}
	// Once a valid pi has been seen (a proposal), a context without one (a
	// certificate check, a locking verifier) uses it.
	withPiSeats := seatsFor(t, RoundContext{SelectionPeriod: 44, EntropyEpoch: 17, Height: 890, Pi: pi})
	if !reflect.DeepEqual(seatsFor(t, RoundContext{SelectionPeriod: 44, EntropyEpoch: 17, Height: 890}), withPiSeats) {
		t.Fatal("a round without pi must use the verified pi of the round")
	}
}

// Below seed_v2_from_height nothing changes: v1, parent hash included.
func TestSeedV2_BelowTheHeightIsV1(t *testing.T) {
	seedV2Env(t)
	t.Cleanup(SetSeedV2FromHeightForTest(0))
	a := seatsFor(t, RoundContext{SelectionPeriod: 44, EntropyEpoch: 17, PrevHash: []byte("parent-a"), Height: 890})
	b := seatsFor(t, RoundContext{SelectionPeriod: 44, EntropyEpoch: 17, PrevHash: []byte("parent-b"), Height: 890})
	if reflect.DeepEqual(a, b) {
		t.Fatal("v1 seeds on the parent hash (sanity: the parent must change the draw)")
	}
}

// RoundContextForBlock carries the block's pi; the locking context reads the
// verified one; the locking verifier needs no stored parent under seed v2.
func TestSeedV2_ContextsCarryPi(t *testing.T) {
	seedV2Env(t)
	pi, _ := SignCommitteePi(890, 2)
	if rc := RoundContextForBlock(&config.ZKBlock{BlockNumber: 890, Period: 2, CommitteePi: pi}); string(rc.Pi) != string(pi) {
		t.Fatal("RoundContextForBlock must carry the block's pi")
	}
	if rc := LockingRoundContext(890, 2, nil); string(rc.Pi) != string(pi) {
		t.Fatal("LockingRoundContext must carry the verified pi of the round")
	}
	prev := lockingParentFn
	t.Cleanup(func() { lockingParentFn = prev })
	lockingParentFn = func(uint64) ([]byte, error) { return nil, errors.New("parent not stored") }
	if _, err := LockingVerifierAt(890); err != nil {
		t.Fatalf("under seed v2 the locking verifier must not need the parent: %v", err)
	}
	if _, err := LockingVerifierAt(870); err == nil {
		t.Fatal("below seed v2 the parent is still required")
	}
}
