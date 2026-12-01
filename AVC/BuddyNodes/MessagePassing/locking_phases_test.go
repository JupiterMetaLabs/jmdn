package MessagePassing

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"testing"

	"gossipnode/AVC/BuddyNodes/MessagePassing/BLS_Signer"
	"gossipnode/config"
	"gossipnode/internal/locking"

	"github.com/ethereum/go-ethereum/common"
	"github.com/libp2p/go-libp2p/core/peer"
)

// Stand-in signatures: a member's key is its name, its signature on msg is
// sha256(name | msg). The phase logic does not depend on BLS.
func lkSign(member string, msg []byte) []byte {
	h := sha256.Sum256(append([]byte(member+"|"), msg...))
	return h[:]
}

func lkVerify(pub, msg, sig []byte) error {
	if !bytes.Equal(lkSign(string(pub), msg), sig) {
		return errors.New("bad signature")
	}
	return nil
}

const lkChain = 7000

var lkChA0 = common.BytesToHash([]byte{0xa, 0}).Hex()

func lkCommittee(names ...string) locking.Committee {
	c := locking.Committee{Members: map[string][]byte{}}
	for _, n := range names {
		c.Members[n] = []byte(n)
	}
	return c
}

// setupLocking wires the phase code to a fresh ledger, a fixed committee per
// period, the stand-in signatures, and locking from height 10.
func setupLocking(t *testing.T) {
	t.Helper()
	prevFrom, prevLedger, prevVer, prevSign, prevLocal := lockingFromHeightFn, lockingLedger, lockingVerifierAt, lockingSign, lockingLocalBlock
	t.Cleanup(func() {
		lockingFromHeightFn, lockingLedger, lockingVerifierAt, lockingSign, lockingLocalBlock = prevFrom, prevLedger, prevVer, prevSign, prevLocal
	})
	// This node received proposal A at (10, 0).
	lockingLocalBlock = func(hash string) *config.ZKBlock {
		if hash != "0xa" {
			return nil
		}
		return &config.ZKBlock{BlockNumber: 10, Period: 0, ConsensusHash: common.HexToHash(lkChA0)}
	}
	lockingFromHeightFn = func() uint64 { return 10 }
	lockingLedger = locking.NewLedger()
	committees := map[uint64]locking.Committee{
		0: lkCommittee("self", "m2", "m3", "m4"),
		1: lkCommittee("self", "m2", "m3", "m5"),
		2: lkCommittee("self", "m3", "m4", "m5"),
	}
	lockingVerifierAt = func(uint64) (locking.Verifier, error) {
		return locking.Verifier{
			ChainID: lkChain,
			Committee: func(_, p uint64) (locking.Committee, error) {
				c, ok := committees[p]
				if !ok {
					return locking.Committee{}, errors.New("no committee")
				}
				return c, nil
			},
			Verify: lkVerify,
		}, nil
	}
	lockingSign = func(msg []byte) (BLS_Signer.BLSresponse, error) {
		return BLS_Signer.BLSresponse{Signature: hex.EncodeToString(lkSign("self", msg)), Agree: true, PubKey: hex.EncodeToString([]byte("self"))}, nil
	}
}

func lkPQC(h, p uint64, block, ch string, signers ...string) *locking.PQC {
	q := &locking.PQC{Height: h, Period: p, BlockHash: block, ConsensusHash: ch}
	for _, s := range signers {
		q.Votes = append(q.Votes, locking.Vote{Signer: s, Sig: lkSign(s, locking.PrepareMessage(lkChain, h, p, block, ch))})
	}
	return q
}

func lkTimeout(signer string, h, p uint64, high *locking.PQC) locking.Timeout {
	return locking.Timeout{Signer: signer, Height: h, Period: p, HighPQC: high, Sig: lkSign(signer, locking.TimeoutMessage(lkChain, h, p, high))}
}

func TestLockingPrepare(t *testing.T) {
	setupLocking(t)
	resp, err := lockingPrepare(10, 0, "0xa", lkChA0, nil)
	if err != nil {
		t.Fatalf("prepare at period 0: %v", err)
	}
	sig, _ := hex.DecodeString(resp.Signature)
	if lkVerify([]byte("self"), locking.PrepareMessage(lkChain, 10, 0, "0xa", lkChA0), sig) != nil {
		t.Fatal("the answer must be a PREPARE signature over the block")
	}
	if _, err := lockingPrepare(10, 0, "0xb", "0xch-b-0", nil); err == nil {
		t.Fatal("a second block at the same period must be refused")
	}
	if _, err := lockingPrepare(10, 1, "0xa", "0xch-a-1", nil); err == nil {
		t.Fatal("period 1 without TC(0) must be refused")
	}
	tc0 := &locking.TC{Height: 10, Period: 0, Timeouts: []locking.Timeout{
		lkTimeout("m2", 10, 0, nil), lkTimeout("m3", 10, 0, nil), lkTimeout("m4", 10, 0, nil),
	}}
	if _, err := lockingPrepare(10, 1, "0xb", "0xch-b-1", tc0); err != nil {
		t.Fatalf("period 1 with a valid empty TC(0): %v", err)
	}
	forged := &locking.TC{Height: 10, Period: 0, Timeouts: []locking.Timeout{
		lkTimeout("m2", 10, 0, nil), lkTimeout("m3", 10, 0, nil),
	}}
	if _, err := lockingPrepare(10, 2, "0xb", "0xch-b-2", forged); err == nil {
		t.Fatal("a TC below quorum must be refused")
	}
}

func TestLockingCommitLocksAndTimeoutCarriesIt(t *testing.T) {
	setupLocking(t)
	if _, err := lockingCommit(lkPQC(10, 0, "0xa", lkChA0, "m2", "m3")); err == nil {
		t.Fatal("a prepare certificate below quorum must be refused")
	}
	pqc := lkPQC(10, 0, "0xa", lkChA0, "self", "m2", "m3")
	resp, err := lockingCommit(pqc)
	if err != nil {
		t.Fatalf("commit: %v", err)
	}
	sig, _ := hex.DecodeString(resp.Signature)
	if lkVerify([]byte("self"), locking.CommitMessage(lkChain, 10, "0xa", lkChA0), sig) != nil {
		t.Fatal("the answer must be a COMMIT signature over the block")
	}

	// Locked on A: B at period 1 with an empty TC(0) is refused.
	tc0 := &locking.TC{Height: 10, Period: 0, Timeouts: []locking.Timeout{
		lkTimeout("m2", 10, 0, nil), lkTimeout("m3", 10, 0, nil), lkTimeout("m4", 10, 0, nil),
	}}
	if _, err := lockingPrepare(10, 1, "0xb", "0xch-b-1", tc0); err == nil {
		t.Fatal("a locked member must not prepare another block")
	}

	// Timing out of period 0 reports the lock.
	to, err := lockingTimeout("self", 10, 0, nil)
	if err != nil || to.HighPQC == nil || to.HighPQC.BlockHash != "0xa" {
		t.Fatalf("the timeout must carry the lock: %+v %v", to, err)
	}
	if lkVerify([]byte("self"), locking.TimeoutMessage(lkChain, 10, 0, to.HighPQC), to.Sig) != nil {
		t.Fatal("the timeout signature must bind the reported certificate")
	}
	// Period 1 needs TC(0); a repeat at a period already timed out does not.
	if _, err := lockingTimeout("self", 10, 1, nil); err == nil {
		t.Fatal("a first timeout at period 1 without TC(0) must be refused")
	}
	if _, err := lockingTimeout("self", 10, 1, tc0); err != nil {
		t.Fatalf("timeout at period 1 with TC(0): %v", err)
	}
	again, err := lockingTimeout("self", 10, 1, nil)
	if err != nil || again.HighPQC == nil || again.HighPQC.BlockHash != "0xa" {
		t.Fatalf("a repeated timeout returns the recorded report: %+v %v", again, err)
	}
}

func TestLockingPhasesRefusedBelowHeight(t *testing.T) {
	setupLocking(t)
	if _, err := lockingCommit(lkPQC(9, 0, "0xa", "0xch", "self", "m2", "m3")); err == nil {
		t.Fatal("a commit below the locking height must be refused")
	}
	if _, err := lockingTimeout("self", 9, 0, nil); err == nil {
		t.Fatal("a timeout below the locking height must be refused")
	}
}

func TestLockingRefusedWithoutVerifier(t *testing.T) {
	setupLocking(t)
	lockingVerifierAt = nil
	if _, err := lockingPrepare(10, 0, "0xa", "0xch", nil); err == nil {
		t.Fatal("without a wired verifier nothing is signed")
	}
}

func TestLockingCommitNeedsTheLocalProposal(t *testing.T) {
	setupLocking(t)
	// Same block hash, but a period the local proposal does not have.
	if _, err := lockingCommit(lkPQC(10, 1, "0xa", lkChA0, "self", "m2", "m3")); err == nil {
		t.Fatal("a certificate for a period this node never saw the block at must be refused")
	}
	// A block this node never received.
	if _, err := lockingCommit(lkPQC(10, 0, "0xb", lkChA0, "self", "m2", "m3")); err == nil {
		t.Fatal("a certificate for a block this node never received must be refused")
	}
}

func TestLockingRequesterMustBeTheSequencer(t *testing.T) {
	prev := lockingAuthorizeSender
	t.Cleanup(func() { lockingAuthorizeSender = prev })
	lockingAuthorizeSender = func(string, bool) (bool, bool) { return true, false }
	if lockingRequesterOK(peer.ID("x")) == nil {
		t.Fatal("without a known sequencer, locking requests must be refused")
	}
	lockingAuthorizeSender = func(string, bool) (bool, bool) { return false, true }
	if lockingRequesterOK(peer.ID("x")) == nil {
		t.Fatal("a peer other than the sequencer must be refused")
	}
	lockingAuthorizeSender = func(string, bool) (bool, bool) { return true, true }
	if err := lockingRequesterOK(peer.ID("x")); err != nil {
		t.Fatalf("the sequencer is accepted: %v", err)
	}
}
