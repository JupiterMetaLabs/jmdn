package messaging

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strings"
	"testing"

	blssign "gossipnode/AVC/BLS/bls-sign"
	BLS_Signer "gossipnode/AVC/BuddyNodes/MessagePassing/BLS_Signer"
	"gossipnode/Security"
	"gossipnode/config"
	"gossipnode/internal/locking"

	"github.com/ethereum/go-ethereum/common"
)

func withHeaderBindingFrom(t *testing.T, from uint64) {
	t.Helper()
	prev := headerBindingFromHeightFn
	headerBindingFromHeightFn = func() uint64 { return from }
	t.Cleanup(func() { headerBindingFromHeightFn = prev })
}

func withLockingFrom(t *testing.T, from uint64) {
	t.Helper()
	prev := lockingFromHeightFn
	lockingFromHeightFn = func() uint64 { return from }
	t.Cleanup(func() { lockingFromHeightFn = prev })
}

func lockingBLSKey(t *testing.T) (priv, pub []byte) {
	t.Helper()
	// Not every 32-byte string is a valid scalar; draw until one is.
	for i := 0; i < 64; i++ {
		raw := make([]byte, 32)
		if _, err := rand.Read(raw); err != nil {
			t.Fatal(err)
		}
		if priv, pub, err := blssign.GenerateBLSKeyPairFromRawPrivKey(raw); err == nil {
			return priv, pub
		}
	}
	t.Fatal("could not draw a BLS key")
	return nil, nil
}

func signedResponse(t *testing.T, priv, pub, msg []byte, peerID string) BLS_Signer.BLSresponse {
	t.Helper()
	sig, err := blssign.BLSSign(priv, msg)
	if err != nil {
		t.Fatal(err)
	}
	return BLS_Signer.BLSresponse{Signature: hex.EncodeToString(sig), Agree: true, PubKey: hex.EncodeToString(pub), PeerID: peerID}
}

const (
	lkBlockHash = "0x1111111111111111111111111111111111111111111111111111111111111111"
	lkConsensus = "0x2222222222222222222222222222222222222222222222222222222222222222"
)

func TestVerifyCertResponse_DomainByHeight(t *testing.T) {
	withLockingFrom(t, 100)
	chain := BLS_Signer.DomainChainID()
	priv, pub := lockingBLSKey(t)

	commitAt100 := signedResponse(t, priv, pub, locking.CommitMessage(chain, 100, lkBlockHash, lkConsensus), "p1")
	if err := VerifyCertResponse(commitAt100, chain, 100, lkBlockHash, lkConsensus, 1); err != nil {
		t.Fatalf("a COMMIT must verify at a locked height: %v", err)
	}
	if err := VerifyCertResponse(commitAt100, chain, 100, lkBlockHash, lkConsensus, -1); err == nil {
		t.Fatal("only approvals count at a locked height")
	}

	v3, err := BLS_Signer.CanonicalVoteMessageV3(chain, 100, lkBlockHash, lkConsensus, 1)
	if err != nil {
		t.Fatal(err)
	}
	voteAt100 := signedResponse(t, priv, pub, v3, "p1")
	if err := VerifyCertResponse(voteAt100, chain, 100, lkBlockHash, lkConsensus, 1); err == nil {
		t.Fatal("a v3 vote must not count toward a certificate at a locked height")
	}

	v3at99, _ := BLS_Signer.CanonicalVoteMessageV3(chain, 99, lkBlockHash, lkConsensus, 1)
	if err := VerifyCertResponse(signedResponse(t, priv, pub, v3at99, "p1"), chain, 99, lkBlockHash, lkConsensus, 1); err != nil {
		t.Fatalf("a v3 vote must verify below the locking height: %v", err)
	}
	commitAt99 := signedResponse(t, priv, pub, locking.CommitMessage(chain, 99, lkBlockHash, lkConsensus), "p1")
	if err := VerifyCertResponse(commitAt99, chain, 99, lkBlockHash, lkConsensus, 1); err == nil {
		t.Fatal("a COMMIT must not count below the locking height")
	}
	// A PREPARE is not a COMMIT.
	prep := signedResponse(t, priv, pub, locking.PrepareMessage(chain, 100, 0, lkBlockHash, lkConsensus), "p1")
	if err := VerifyCertResponse(prep, chain, 100, lkBlockHash, lkConsensus, 1); err == nil {
		t.Fatal("a PREPARE must not count as a COMMIT")
	}
}

func TestCertAggregateMessage_ByHeight(t *testing.T) {
	withLockingFrom(t, 100)
	chain := BLS_Signer.DomainChainID()
	locked, _ := certAggregateMessage(chain, 100, lkBlockHash, lkConsensus)
	if string(locked) != string(locking.CommitMessage(chain, 100, lkBlockHash, lkConsensus)) {
		t.Fatalf("locked height must aggregate over the COMMIT message, got %s", locked)
	}
	before, _ := certAggregateMessage(chain, 99, lkBlockHash, lkConsensus)
	v3, _ := BLS_Signer.CanonicalVoteMessageV3(chain, 99, lkBlockHash, lkConsensus, 1)
	if string(before) != string(v3) {
		t.Fatalf("below the locking height the v3 approval is aggregated, got %s", before)
	}
}

func TestLockedHeight_NoFallbacks(t *testing.T) {
	withLockingFrom(t, 100)
	prevTrust := TrustSequencerCertificate
	TrustSequencerCertificate = true
	t.Cleanup(func() { TrustSequencerCertificate = prevTrust })

	short := CertificateResult{CommitteeSize: 7, Threshold: 5, YesVotes: 2}
	res, err := relaxForTrustedSequencer("test", short, nil, nil, lkBlockHash, lkConsensus, 100)
	if err != nil || res.Reached {
		t.Fatalf("sequencer trust must not relax a locked height: %+v %v", res, err)
	}
	if _, err := VerifyCertificate(nil, lkBlockHash, lkConsensus, 100); !errors.Is(err, ErrLockingNeedsCommitteeV2) {
		t.Fatalf("the round-less verifier must refuse a locked height, got %v", err)
	}
}

func TestLockingCommitteeSource_FailsClosedWithoutV2(t *testing.T) {
	prev := CommitteeV2Enabled
	CommitteeV2Enabled = false
	t.Cleanup(func() { CommitteeV2Enabled = prev })
	if _, err := LockingCommitteeSource(nil)(100, 0); !errors.Is(err, ErrLockingNeedsCommitteeV2) {
		t.Fatalf("without committee v2 there is no committee for the rule, got %v", err)
	}
}

func TestAdvanceWithTimeoutCertificate(t *testing.T) {
	pp := NewProposerPeriods()
	if !pp.AdvanceWithTimeoutCertificate(50, 1) || pp.PeriodFor(50) != 1 {
		t.Fatalf("0 -> 1 with TC(0): got %d", pp.PeriodFor(50))
	}
	if pp.AdvanceWithTimeoutCertificate(50, 1) {
		t.Fatal("must not move to a period it is already at")
	}
	pp.NoteRefusal(50, "b1", 900)
	if !pp.AdvanceWithTimeoutCertificate(50, 2) || pp.PeriodFor(50) != 2 {
		t.Fatalf("hints play no part: got %d", pp.PeriodFor(50))
	}
}

func TestValidateLockingConfig(t *testing.T) {
	// Off always passes.
	withLockingFrom(t, 0)
	if err := ValidateLockingConfig(); err != nil {
		t.Fatalf("off must always pass: %v", err)
	}

	// On, but header binding off: refused — the lock would protect a BlockHash
	// that does not yet cover the header.
	withLockingFrom(t, 1000)
	withHeaderBindingFrom(t, 0)
	if err := ValidateLockingConfig(); err == nil {
		t.Fatal("locking must refuse a run with header binding off")
	}

	// On, but starting below header binding: refused.
	withHeaderBindingFrom(t, 2000)
	if err := ValidateLockingConfig(); err == nil {
		t.Fatal("locking_from_height below header_binding_from_height must be refused")
	}

	// Header binding satisfied, committee v2 on, but ThebeDB off: refused.
	withHeaderBindingFrom(t, 1000)
	prevThebe := thebeEnabledFn
	thebeEnabledFn = func() bool { return false }
	t.Cleanup(func() { thebeEnabledFn = prevThebe })
	prevV2 := CommitteeV2Enabled
	CommitteeV2Enabled = true
	if err := ValidateLockingConfig(); err == nil {
		t.Fatal("locking must refuse a node without ThebeDB")
	}
	CommitteeV2Enabled = prevV2

	// Header binding satisfied (from >= hb), but no committee v2: still refused.
	withHeaderBindingFrom(t, 1000)
	prev := CommitteeV2Enabled
	CommitteeV2Enabled = false
	t.Cleanup(func() { CommitteeV2Enabled = prev })
	if err := ValidateLockingConfig(); err == nil {
		t.Fatal("the rule needs committee v2")
	}
}

func TestVerifyLockedBody(t *testing.T) {
	parent := common.HexToHash("0x77")
	b := &config.ZKBlock{BlockNumber: 500, Period: 1, Slot: 500, PrevHash: parent, Transactions: []config.Transaction{}}
	b.BlockHash = Security.ExpectedBlockHash(b, RecomputeBlockHashFromTxs(b.Transactions))
	b.ConsensusHash = Security.RecomputeBlockHashWithConsensusFields(b)
	pqc := &locking.PQC{Height: 500, Period: 1, BlockHash: strings.ToUpper(b.BlockHash.Hex()), ConsensusHash: b.ConsensusHashHex()}
	if err := VerifyLockedBody(b, parent.Bytes(), pqc); err != nil {
		t.Fatalf("the certified body: %v", err)
	}
	bad := func(name string, mutate func(*config.ZKBlock), prev []byte) {
		t.Helper()
		cp := *b
		mutate(&cp)
		if err := VerifyLockedBody(&cp, prev, pqc); err == nil {
			t.Fatalf("%s must be refused", name)
		}
	}
	bad("another height", func(c *config.ZKBlock) { c.BlockNumber = 501 }, parent.Bytes())
	// The copy a member holds may be the block's later proposal: same content,
	// another period and consensus hash. It is accepted (the caller requires
	// f+1 identical contents).
	later := *b
	later.Period = 2
	later.ConsensusHash = Security.RecomputeBlockHashWithConsensusFields(&later)
	if err := VerifyLockedBody(&later, parent.Bytes(), pqc); err != nil {
		t.Fatalf("the block's later proposal must be accepted: %v", err)
	}
	if err := VerifyLockedBody(b, nil, pqc); err == nil {
		t.Fatal("without the parent hash nothing can be checked")
	}
	bad("another parent", func(c *config.ZKBlock) {
		c.PrevHash = common.HexToHash("0x78")
	}, parent.Bytes())
	// A different parent with a consensus hash recomputed to match is still
	// refused: the parent is compared directly.
	bad("another parent, consensus hash recomputed", func(c *config.ZKBlock) {
		c.PrevHash = common.HexToHash("0x78")
		c.ConsensusHash = Security.RecomputeBlockHashWithConsensusFields(c)
	}, parent.Bytes())
	bad("transactions that do not hash to the block hash", func(c *config.ZKBlock) {
		c.Transactions = []config.Transaction{{Nonce: 7}}
	}, parent.Bytes())
	bad("tampered consensus fields", func(c *config.ZKBlock) { c.SeedEpoch = 9 }, parent.Bytes())
	if err := VerifyLockedBody(nil, parent.Bytes(), pqc); err == nil {
		t.Fatal("nil must be refused")
	}
}
