package Sequencer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
	"testing"

	BLS_Signer "gossipnode/AVC/BuddyNodes/MessagePassing/BLS_Signer"
	"gossipnode/config"
	"gossipnode/internal/locking"
	"gossipnode/messaging"

	"github.com/ethereum/go-ethereum/common"
	"github.com/libp2p/go-libp2p/core/peer"
)

type lkMemStore struct{ m map[string][]byte }

func (s *lkMemStore) Get(k string) ([]byte, error) { return s.m[k], nil }
func (s *lkMemStore) Put(k string, v []byte) error {
	s.m[k] = append([]byte(nil), v...)
	return nil
}

func lkSign(member string, msg []byte) []byte {
	h := sha256.Sum256(append([]byte(member+"|"), msg...))
	return h[:]
}

const lkChain = 7000

func setupSequencerLocking(t *testing.T) {
	t.Helper()
	prevStore, prevVer := lockingTCStore, lockingVerifierFor
	t.Cleanup(func() { lockingTCStore, lockingVerifierFor = prevStore, prevVer })
	lockingTCStore = &lkMemStore{m: map[string][]byte{}}
	committee := locking.Committee{Members: map[string][]byte{"m1": []byte("m1"), "m2": []byte("m2"), "m3": []byte("m3"), "m4": []byte("m4")}}
	lockingVerifierFor = func([]byte) locking.Verifier {
		return locking.Verifier{
			ChainID:   lkChain,
			Committee: func(_, _ uint64) (locking.Committee, error) { return committee, nil },
			Verify: func(pub, msg, sig []byte) error {
				if !bytes.Equal(lkSign(string(pub), msg), sig) {
					return errors.New("bad signature")
				}
				return nil
			},
		}
	}
}

func lkBlock(h, p uint64, hashByte byte) *config.ZKBlock {
	return &config.ZKBlock{BlockNumber: h, Period: p, BlockHash: common.BytesToHash([]byte{hashByte}), ConsensusHash: common.BytesToHash([]byte{hashByte, byte(p)})}
}

func lkTC(h, p uint64, high *locking.PQC, signers ...string) *locking.TC {
	tc := &locking.TC{Height: h, Period: p}
	for _, s := range signers {
		tc.Timeouts = append(tc.Timeouts, locking.Timeout{Signer: s, Height: h, Period: p, HighPQC: high, Sig: lkSign(s, locking.TimeoutMessage(lkChain, h, p, high))})
	}
	return tc
}

func TestLockingJustification(t *testing.T) {
	setupSequencerLocking(t)
	if tc, err := lockingJustification(lkBlock(20, 0, 0xa)); err != nil || tc != nil {
		t.Fatalf("period 0 needs no TC: %v %v", tc, err)
	}
	if _, err := lockingJustification(lkBlock(20, 1, 0xa)); !errors.Is(err, ErrLockingNoJustification) {
		t.Fatalf("period 1 without a stored TC(0) must be refused, got %v", err)
	}

	// TC(0) carrying a prepare certificate for block A.
	a0 := lkBlock(20, 0, 0xa)
	pqc := &locking.PQC{Height: 20, Period: 0, BlockHash: a0.BlockHash.Hex(), ConsensusHash: a0.ConsensusHashHex()}
	for _, s := range []string{"m1", "m2", "m3"} {
		pqc.Votes = append(pqc.Votes, locking.Vote{Signer: s, Sig: lkSign(s, locking.PrepareMessage(lkChain, 20, 0, pqc.BlockHash, pqc.ConsensusHash))})
	}
	if err := saveLockingTC(lkTC(20, 0, pqc, "m1", "m2", "m3")); err != nil {
		t.Fatal(err)
	}
	if _, err := lockingJustification(lkBlock(20, 1, 0xb)); !errors.Is(err, ErrLockingValue) {
		t.Fatalf("a different block at period 1 must be refused, got %v", err)
	}
	if tc, err := lockingJustification(lkBlock(20, 1, 0xa)); err != nil || tc == nil {
		t.Fatalf("re-proposing A at period 1 must be allowed: %v %v", tc, err)
	}

	// A stored TC that does not verify is not used.
	if err := saveLockingTC(lkTC(20, 1, nil, "m1", "m2")); err != nil {
		t.Fatal(err)
	}
	if _, err := lockingJustification(lkBlock(20, 2, 0xa)); err == nil {
		t.Fatal("a stored TC below quorum must not justify a proposal")
	}
}

func TestBuildPQC(t *testing.T) {
	setupSequencerLocking(t)
	b := lkBlock(30, 0, 0xc)
	msg := locking.PrepareMessage(lkChain, 30, 0, b.BlockHash.Hex(), b.ConsensusHashHex())
	resp := func(peer string, agree bool, sig []byte) BLS_Signer.BLSresponse {
		return BLS_Signer.BLSresponse{PeerID: peer, Agree: agree, Signature: hex.EncodeToString(sig)}
	}
	q := buildPQC(b, []BLS_Signer.BLSresponse{
		resp("m1", true, lkSign("m1", msg)),
		resp("m1", true, lkSign("m1", msg)), // repeated
		resp("m2", false, nil),              // rejection, unsigned
		resp("m3", true, lkSign("m3", msg)),
		resp("m4", true, []byte("garbage")), // does not verify
		resp("m9", true, lkSign("m9", msg)), // not seated
	})
	v := lockingVerifierFor(nil)
	keepVerifiablePrepares(v, q)
	if len(q.Votes) != 2 {
		t.Fatalf("want the 2 valid seated prepares, got %d", len(q.Votes))
	}
	if err := v.VerifyPQC(q); !errors.Is(err, locking.ErrNoQuorum) {
		t.Fatalf("2 of 4 is below quorum, got %v", err)
	}
	q = buildPQC(b, []BLS_Signer.BLSresponse{resp("m1", true, lkSign("m1", msg)), resp("m2", true, lkSign("m2", msg)), resp("m4", true, []byte("x")), resp("m3", true, lkSign("m3", msg))})
	keepVerifiablePrepares(v, q)
	if err := v.VerifyPQC(q); err != nil {
		t.Fatalf("one bad answer must not spoil a quorum of good ones: %v", err)
	}
}

func TestKeepVerifiableTimeouts(t *testing.T) {
	setupSequencerLocking(t)
	tc := lkTC(31, 0, nil, "m1", "m2", "m3")
	tc.Timeouts = append(tc.Timeouts, locking.Timeout{Signer: "m4", Height: 31, Period: 0, Sig: []byte("bad")})
	v := lockingVerifierFor(nil)
	keepVerifiableTimeouts(v, tc)
	if len(tc.Timeouts) != 3 {
		t.Fatalf("the bad timeout must be dropped, left %d", len(tc.Timeouts))
	}
	if _, err := v.VerifyTC(tc); err != nil {
		t.Fatalf("the remaining timeouts make a valid TC: %v", err)
	}
}

func TestResumeLockingPeriod(t *testing.T) {
	setupSequencerLocking(t)
	const h = 777001
	for p := uint64(0); p < 3; p++ {
		if err := saveLockingTC(lkTC(h, p, nil, "m1", "m2", "m3")); err != nil {
			t.Fatal(err)
		}
	}
	ResumeLockingPeriod(h)
	if got := messaging.DefaultProposerPeriods.PeriodFor(h); got != 3 {
		t.Fatalf("after TC(0..2) the height continues at period 3, got %d", got)
	}
	messaging.DefaultProposerPeriods.ForgetThrough(h)
}

func TestKeepConsistentTimeouts(t *testing.T) {
	a := &locking.PQC{Height: 5, Period: 0, BlockHash: "0xaa", ConsensusHash: "0x01"}
	b := &locking.PQC{Height: 5, Period: 0, BlockHash: "0xbb", ConsensusHash: "0x02"}
	upper := *a
	upper.BlockHash = "0xAA"
	tc := &locking.TC{Height: 5, Period: 1, Timeouts: []locking.Timeout{
		{Signer: "m1", HighPQC: a}, {Signer: "m2", HighPQC: b}, {Signer: "m3", HighPQC: &upper}, {Signer: "m4"},
	}}
	keepConsistentTimeouts(tc)
	if len(tc.Timeouts) != 3 {
		t.Fatalf("only the conflicting entry is dropped (case is not a conflict), kept %d", len(tc.Timeouts))
	}
	for _, to := range tc.Timeouts {
		if to.Signer == "m2" {
			t.Fatal("the conflicting certificate must be dropped")
		}
	}
}

func TestLockedProposal(t *testing.T) {
	setupSequencerLocking(t)
	const h = 777101
	t.Cleanup(func() { messaging.DefaultProposerPeriods.ForgetThrough(h) })
	if b, err := LockedProposal(h, nil); err != nil || b != nil {
		t.Fatalf("period 0: any block: %v %v", b, err)
	}
	x := lkBlock(h, 0, 0x5)
	pqc := &locking.PQC{Height: h, Period: 0, BlockHash: x.BlockHash.Hex(), ConsensusHash: x.ConsensusHashHex()}
	for _, s := range []string{"m1", "m2", "m3"} {
		pqc.Votes = append(pqc.Votes, locking.Vote{Signer: s, Sig: lkSign(s, locking.PrepareMessage(lkChain, h, 0, pqc.BlockHash, pqc.ConsensusHash))})
	}
	if err := saveLockingTC(lkTC(h, 0, pqc, "m1", "m2", "m3")); err != nil {
		t.Fatal(err)
	}
	if _, err := LockedProposal(h, nil); !errors.Is(err, ErrLockingValue) {
		t.Fatalf("locked on a block whose body is not held: must refuse, got %v", err)
	}
	if err := saveLockedBlock(x); err != nil {
		t.Fatal(err)
	}
	b, err := LockedProposal(h, nil)
	if err != nil || b == nil || b.BlockHash != x.BlockHash {
		t.Fatalf("the locked block must be proposed again: %v %v", b, err)
	}
}

func TestPruneLockingState(t *testing.T) {
	setupSequencerLocking(t)
	st := lockingTCStore.(*lkMemStore)
	const h = 777201
	for p := uint64(0); p < 2; p++ {
		if err := saveLockingTC(lkTC(h, p, nil, "m1", "m2", "m3")); err != nil {
			t.Fatal(err)
		}
	}
	a, b := lkBlock(h, 0, 0x6), lkBlock(h, 1, 0x7)
	for _, blk := range []*config.ZKBlock{a, b, a} { // a twice: indexed once
		if err := saveLockedBlock(blk); err != nil {
			t.Fatal(err)
		}
	}
	if idx, _ := lockedBlockIndex(h); len(idx) != 2 {
		t.Fatalf("two distinct bodies must be indexed, got %v", idx)
	}
	// Another height is left alone.
	other := lkBlock(h+1, 0, 0x8)
	if err := saveLockedBlock(other); err != nil {
		t.Fatal(err)
	}

	if err := PruneLockingState(h); err != nil {
		t.Fatal(err)
	}
	for k, v := range st.m {
		if len(v) != 0 && !strings.Contains(k, strconv.FormatUint(h+1, 10)) {
			t.Errorf("%s must be cleared after the height is committed", k)
		}
	}
	if tc, _ := loadLockingTC(h, 0); tc != nil {
		t.Error("timeout certificates of a committed height must be gone")
	}
	if blk, _ := loadLockedBlock(h, a.BlockHash.Hex()); blk != nil {
		t.Error("locked bodies of a committed height must be gone")
	}
	if blk, _ := loadLockedBlock(h+1, other.BlockHash.Hex()); blk == nil {
		t.Error("another height's locked body must be kept")
	}
	if err := PruneLockingState(h); err != nil {
		t.Fatalf("pruning twice is harmless: %v", err)
	}
}

// A sequencer that does not hold the locked block's body fetches it from the
// prepare certificate's signers, keeps the first copy whose body checks out,
// and stores it.
func TestLockedProposalFetchesMissingBody(t *testing.T) {
	setupSequencerLocking(t)
	const h = 777301
	t.Cleanup(func() { messaging.DefaultProposerPeriods.ForgetThrough(h) })
	prevReq, prevCheck := lockingBodyRequest, lockingBodyCheck
	t.Cleanup(func() { lockingBodyRequest, lockingBodyCheck = prevReq, prevCheck })

	x := lkBlock(h, 0, 0x9)
	// Real peer IDs: fetchLockedBody decodes each signer.
	ids := []string{
		"12D3KooWFci5zowS2aWhTPxY89HxqzAZ6gGtr4BEo9dzrCJfPuD2",
		"12D3KooWGzGk3hBYHnf2RpaJp6v3sSmEmgsPmTpz7ss1xYtHNpgE",
		"12D3KooWKnDdG3iXw9eTFijk3EWSunZcFi54Zka4wmtqtt6rPxc8",
	}
	committee := locking.Committee{Members: map[string][]byte{}}
	for _, id := range ids {
		committee.Members[id] = []byte(id)
	}
	base := lockingVerifierFor
	lockingVerifierFor = func(p []byte) locking.Verifier {
		v := base(p)
		v.Committee = func(_, _ uint64) (locking.Committee, error) { return committee, nil }
		return v
	}
	pqc := &locking.PQC{Height: h, Period: 0, BlockHash: x.BlockHash.Hex(), ConsensusHash: x.ConsensusHashHex()}
	for _, s := range ids {
		pqc.Votes = append(pqc.Votes, locking.Vote{Signer: s, Sig: lkSign(s, locking.PrepareMessage(lkChain, h, 0, pqc.BlockHash, pqc.ConsensusHash))})
	}
	tc := &locking.TC{Height: h, Period: 0}
	for _, s := range ids {
		tc.Timeouts = append(tc.Timeouts, locking.Timeout{Signer: s, Height: h, Period: 0, HighPQC: pqc, Sig: lkSign(s, locking.TimeoutMessage(lkChain, h, 0, pqc))})
	}
	if err := saveLockingTC(tc); err != nil {
		t.Fatal(err)
	}

	// First signer answers with a wrong block, second has none, third is right.
	asked := 0
	lockingBodyRequest = func(_ context.Context, pid peer.ID, _ uint64, _ string) (*config.ZKBlock, error) {
		asked++
		switch pid.String() {
		case ids[0]:
			return lkBlock(h, 0, 0x8), nil
		case ids[1]:
			return nil, errors.New("no local copy")
		}
		return x, nil
	}
	lockingBodyCheck = func(b *config.ZKBlock, height uint64, hash string) error {
		if b.BlockNumber != height || !locking.SameBlockHash(b.BlockHash.Hex(), hash) {
			return errors.New("wrong block")
		}
		return nil
	}
	b, err := LockedProposal(h, nil)
	if err != nil || b == nil || b.BlockHash != x.BlockHash {
		t.Fatalf("the locked block must be fetched and proposed: %v %v", b, err)
	}
	if asked != 3 {
		t.Fatalf("signers are asked until one returns the right block, asked %d", asked)
	}
	if stored, _ := loadLockedBlock(h, x.BlockHash.Hex()); stored == nil {
		t.Fatal("the fetched body must be stored")
	}

	// Nobody has it: refused, with the reason.
	if err := PruneLockingState(h); err != nil {
		t.Fatal(err)
	}
	if err := saveLockingTC(tc); err != nil {
		t.Fatal(err)
	}
	lockingBodyRequest = func(context.Context, peer.ID, uint64, string) (*config.ZKBlock, error) {
		return nil, errors.New("no local copy")
	}
	if _, err := LockedProposal(h, nil); !errors.Is(err, ErrLockingValue) {
		t.Fatalf("without any copy the proposal must be refused, got %v", err)
	}
}

// A submitted block replaced by the locked block is reported once, when the
// round ends, and a block with a prepare certificate is not reported as not
// landed.
func TestSupersededAndLockedReports(t *testing.T) {
	setupSequencerLocking(t)
	prevFrom := messaging.SetLockingFromHeightForTest(1)
	t.Cleanup(func() { messaging.SetLockingFromHeightForTest(prevFrom) })
	var reasons []string
	prev := sendRejectionReport
	sendRejectionReport = func(_ *config.ZKBlock, reason, _ string) { reasons = append(reasons, reason) }
	t.Cleanup(func() { sendRejectionReport = prev })

	const h = 777401
	DeferSupersededReport(lkBlock(h, 0, 0x1), "0xlocked")
	if len(reasons) != 0 {
		t.Fatal("nothing is reported at the swap")
	}
	flushSupersededReports(h)
	flushSupersededReports(h)
	if len(reasons) != 1 || reasons[0] != supersededReason {
		t.Fatalf("one superseded report at the end of the round, got %v", reasons)
	}

	x := lkBlock(h, 0, 0x2)
	if lockedBlockMayCommit(x) {
		t.Fatal("a block without a prepare certificate is not pending")
	}
	if err := saveLockedBlock(x); err != nil {
		t.Fatal(err)
	}
	if !lockedBlockMayCommit(x) {
		t.Fatal("a block with a prepare certificate at a locked height may still commit")
	}
}
