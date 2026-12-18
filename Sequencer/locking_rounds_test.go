package Sequencer

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	BLS_Signer "gossipnode/AVC/BuddyNodes/MessagePassing/BLS_Signer"
	"gossipnode/Security"
	"gossipnode/config"
	"gossipnode/internal/locking"
	"gossipnode/messaging"

	"github.com/ethereum/go-ethereum/common"
	"github.com/libp2p/go-libp2p/core/crypto"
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
	// W2: the certificate carries the block's pi, so a node can rebuild the
	// committee that signed it.
	b.CommitteePi = []byte("pi")
	if q = buildPQC(b, nil); string(q.Pi) != "pi" {
		t.Fatalf("PQC must carry the block's pi, got %q", q.Pi)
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
// prepare certificate's signers and keeps it only when f+1 of them return the
// same verified copy.
func TestLockedProposalFetchesMissingBody(t *testing.T) {
	setupSequencerLocking(t)
	const h = 777301
	t.Cleanup(func() { messaging.DefaultProposerPeriods.ForgetThrough(h) })
	prevReq, prevCheck := lockingBodyRequest, lockingBodyCheck
	t.Cleanup(func() { lockingBodyRequest, lockingBodyCheck = prevReq, prevCheck })

	x := lkBlock(h, 0, 0x9)
	// Real peer IDs: fetchLockedBody decodes each signer.
	var ids []string
	for i := 0; i < 4; i++ {
		k, _, err := crypto.GenerateEd25519Key(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		id, err := peer.IDFromPrivateKey(k)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id.String())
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
	lockingBodyCheck = func(b *config.ZKBlock, _ []byte, q *locking.PQC) error {
		if b.BlockNumber != q.Height || !locking.SameBlockHash(b.BlockHash.Hex(), q.BlockHash) {
			return errors.New("wrong block")
		}
		return nil
	}
	altered := *x
	altered.StateRoot = common.HexToHash("0xbad") // not bound by any hash; only agreement catches it

	reset := func() {
		if err := PruneLockingState(h); err != nil {
			t.Fatal(err)
		}
		if err := saveLockingTC(tc); err != nil {
			t.Fatal(err)
		}
	}

	// Committee of 4: f = 1, two matching copies needed. One signer returns
	// another block, one returns nothing, two return the block.
	reset()
	lockingBodyRequest = func(_ context.Context, pid peer.ID, _ uint64, _ string) (*config.ZKBlock, error) {
		switch pid.String() {
		case ids[0]:
			return lkBlock(h, 0, 0x8), nil
		case ids[1]:
			return nil, errors.New("no local copy")
		}
		cp := *x
		return &cp, nil
	}
	b, err := LockedProposal(h, nil)
	if err != nil || b == nil || b.BlockHash != x.BlockHash {
		t.Fatalf("the locked block must be fetched and proposed: %v %v", b, err)
	}
	if stored, _ := loadLockedBlock(h, x.BlockHash.Hex()); stored == nil {
		t.Fatal("the fetched body must be stored")
	}

	// One honest copy and one with an altered unbound field: no f+1 agreement,
	// nothing stored.
	reset()
	lockingBodyRequest = func(_ context.Context, pid peer.ID, _ uint64, _ string) (*config.ZKBlock, error) {
		switch pid.String() {
		case ids[0]:
			cp := *x
			return &cp, nil
		case ids[1]:
			cp := altered
			return &cp, nil
		}
		return nil, errors.New("no local copy")
	}
	if _, err := LockedProposal(h, nil); !errors.Is(err, ErrLockingValue) {
		t.Fatalf("without f+1 matching copies the proposal must be refused, got %v", err)
	}
	if stored, _ := loadLockedBlock(h, x.BlockHash.Hex()); stored != nil {
		t.Fatal("nothing may be stored without agreement")
	}

	// Signers that never answer: the fetch ends at its deadline.
	prevTimeout := lockingBodyFetchTimeout
	lockingBodyFetchTimeout = 200 * time.Millisecond
	t.Cleanup(func() { lockingBodyFetchTimeout = prevTimeout })
	reset()
	lockingBodyRequest = func(ctx context.Context, _ peer.ID, _ uint64, _ string) (*config.ZKBlock, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	start := time.Now()
	if _, err := LockedProposal(h, nil); err == nil {
		t.Fatal("silent signers must not produce a body")
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("the fetch must end at its deadline, took %v", d)
	}
}

// A submitted block replaced by the locked block is reported once, when the
// round ends; a failed round's report for a block with a prepare certificate
// waits for the height to commit and is sent only if another block committed.
func TestSupersededAndLockedReports(t *testing.T) {
	setupSequencerLocking(t)
	prevFrom := messaging.SetLockingFromHeightForTest(1)
	t.Cleanup(func() { messaging.SetLockingFromHeightForTest(prevFrom) })
	var reported []string
	prev := sendRejectionReport
	sendRejectionReport = func(b *config.ZKBlock, reason, _ string) {
		reported = append(reported, b.BlockHash.Hex()+"|"+reason)
	}
	t.Cleanup(func() { sendRejectionReport = prev })
	prevCommitted := committedBlockHash
	committed := map[uint64]common.Hash{}
	committedBlockHash = func(h uint64) (common.Hash, error) { return committed[h], nil }
	t.Cleanup(func() { committedBlockHash = prevCommitted })

	const h = 777401
	sub := lkBlock(h, 0, 0x1)
	DeferSupersededReport(sub, "0xlocked")
	DeferSupersededReport(sub, "0xlocked") // a retried submission is reported once
	if len(reported) != 0 {
		t.Fatal("nothing is reported at the swap")
	}
	flushSupersededReports(h)
	flushSupersededReports(h)
	if len(reported) != 1 || reported[0] != sub.BlockHash.Hex()+"|"+supersededReason {
		t.Fatalf("one superseded report at the end of the round, got %v", reported)
	}

	x, y := lkBlock(h, 0, 0x2), lkBlock(h+1, 0, 0x3)
	if lockedBlockMayCommit(x) {
		t.Fatal("a block without a prepare certificate is not pending")
	}
	if err := saveLockedBlock(x); err != nil {
		t.Fatal(err)
	}
	if !lockedBlockMayCommit(x) {
		t.Fatal("a block with a prepare certificate at a locked height may still commit")
	}
	reported = nil
	deferLockedReport(x, "quorum not reached", "")
	deferLockedReport(y, "quorum not reached", "")
	// x committed at h: its report is dropped. Another block committed at h+1:
	// y's report is sent. Both settle at the commit of h+1 (a skipped height).
	committed[h] = x.BlockHash
	committed[h+1] = lkBlock(h+1, 1, 0x4).BlockHash
	settleLockedReportsThrough(h + 1)
	if len(reported) != 1 || !strings.HasPrefix(reported[0], y.BlockHash.Hex()) {
		t.Fatalf("only the block that did not land is reported, got %v", reported)
	}
	settleLockedReportsThrough(h + 1)
	if len(reported) != 1 {
		t.Fatal("a settled report is not sent again")
	}
}

// lkPeerIDs returns n real peer IDs (fetchLockedBody decodes each signer).
func lkPeerIDs(t *testing.T, n int) []string {
	t.Helper()
	var ids []string
	for i := 0; i < n; i++ {
		k, _, err := crypto.GenerateEd25519Key(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		id, err := peer.IDFromPrivateKey(k)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id.String())
	}
	return ids
}

// The locked block was prepared at period 1, then proposed again at period 2,
// which failed too. Members hold the period-2 copy (one copy per block hash).
// A sequencer without the body must still get it, with the real body check.
func TestLockedProposalFetchesLaterPeriodCopy(t *testing.T) {
	setupSequencerLocking(t)
	const h = 777501
	t.Cleanup(func() { messaging.DefaultProposerPeriods.ForgetThrough(h) })
	prevReq := lockingBodyRequest
	t.Cleanup(func() { lockingBodyRequest = prevReq })

	parent := common.HexToHash("0x77")
	x1 := &config.ZKBlock{BlockNumber: h, Slot: h, Period: 1, PrevHash: parent, Transactions: []config.Transaction{}}
	x1.BlockHash = Security.ExpectedBlockHash(x1, messaging.RecomputeBlockHashFromTxs(x1.Transactions))
	x1.ConsensusHash = Security.RecomputeBlockHashWithConsensusFields(x1)
	x2 := *x1
	x2.Period = 2
	x2.ConsensusHash = Security.RecomputeBlockHashWithConsensusFields(&x2)

	ids := lkPeerIDs(t, 4)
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
	pqc := &locking.PQC{Height: h, Period: 1, BlockHash: x1.BlockHash.Hex(), ConsensusHash: x1.ConsensusHashHex()}
	for _, s := range ids[:3] {
		pqc.Votes = append(pqc.Votes, locking.Vote{Signer: s, Sig: lkSign(s, locking.PrepareMessage(lkChain, h, 1, pqc.BlockHash, pqc.ConsensusHash))})
	}
	for p := uint64(0); p <= 2; p++ {
		var high *locking.PQC
		if p >= 1 {
			high = pqc
		}
		if err := saveLockingTC(lkTC(h, p, high, ids[0], ids[1], ids[2])); err != nil {
			t.Fatal(err)
		}
	}
	lockingBodyRequest = func(context.Context, peer.ID, uint64, string) (*config.ZKBlock, error) {
		cp := x2
		return &cp, nil
	}
	b, err := LockedProposal(h, parent.Bytes())
	if err != nil || b == nil || b.BlockHash != x1.BlockHash {
		t.Fatalf("the block's later-period copy must be accepted: %v %v", b, err)
	}
}

// A commit that skips heights prunes them too.
func TestPruneLockingThroughSkippedHeights(t *testing.T) {
	setupSequencerLocking(t)
	prevFrom := messaging.SetLockingFromHeightForTest(1)
	t.Cleanup(func() { messaging.SetLockingFromHeightForTest(prevFrom) })
	pruneMu.Lock()
	prunedUpTo, prunedKnown = 0, false
	pruneMu.Unlock()
	const h = 777601
	for _, hh := range []uint64{h, h + 3} {
		if err := saveLockingTC(lkTC(hh, 0, nil, "m1", "m2", "m3")); err != nil {
			t.Fatal(err)
		}
		if err := saveLockedBlock(lkBlock(hh, 0, 0x7)); err != nil {
			t.Fatal(err)
		}
	}
	pruneLockingThrough(h - 1)
	pruneLockingThrough(h + 5) // h..h+4 committed in one jump
	for _, hh := range []uint64{h, h + 3} {
		if tc, _ := loadLockingTC(hh, 0); tc != nil {
			t.Fatalf("height %d: timeout certificate left after the jump", hh)
		}
		if b, _ := loadLockedBlock(hh, lkBlock(hh, 0, 0x7).BlockHash.Hex()); b != nil {
			t.Fatalf("height %d: locked body left after the jump", hh)
		}
	}
}

// Held not-landed reports survive a restart before their height commits.
func TestPendingReportsSurviveRestart(t *testing.T) {
	setupSequencerLocking(t)
	var reported []string
	prev := sendRejectionReport
	sendRejectionReport = func(b *config.ZKBlock, reason, _ string) { reported = append(reported, b.BlockHash.Hex()+"|"+reason) }
	t.Cleanup(func() { sendRejectionReport = prev })
	prevCommitted := committedBlockHash
	committedBlockHash = func(uint64) (common.Hash, error) { return common.HexToHash("0xc0ffee"), nil }
	t.Cleanup(func() { committedBlockHash = prevCommitted })
	restart := func() {
		reportsMu.Lock()
		supersededReports = map[uint64][]pendingReport{}
		lockedReports = map[uint64][]pendingReport{}
		reportsLoaded = false
		reportsMu.Unlock()
	}
	restart()
	t.Cleanup(restart)

	const h = 777701
	sub, x := lkBlock(h, 0, 0x1), lkBlock(h, 0, 0x2)
	DeferSupersededReport(sub, "0xlocked")
	deferLockedReport(x, "quorum not reached", "")

	restart() // the process restarts before h commits
	flushSupersededThrough(h)
	settleLockedReportsThrough(h)
	if len(reported) != 2 {
		t.Fatalf("both held reports must be sent after a restart, got %v", reported)
	}
	restart()
	flushSupersededThrough(h)
	settleLockedReportsThrough(h)
	if len(reported) != 2 {
		t.Fatalf("a sent report must not come back after another restart, got %v", reported)
	}
}
