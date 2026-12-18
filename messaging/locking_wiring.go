package messaging

// Committee locking rule (internal/locking, docs/finality.md §4) wiring for the
// messaging package: which heights it governs, the committee a prepare or
// timeout certificate is checked against, and the signature domain a block
// certificate uses.
//
// From consensus.locking_from_height on, a block certificate is a quorum of
// COMMIT signatures (locking.CommitMessage), not v3 vote signatures. Every
// certificate check goes through verifyCertResponse, so a v3 signature never
// counts toward a certificate at a locked height, and a COMMIT signature never
// counts below it. At a locked height there is no sequencer-trust relaxation
// and no pool-wide or legacy fallback: the seated committee of the block's own
// (height, period) decides.

import (
	"bytes"
	"errors"
	"fmt"
	"strings"

	blssign "gossipnode/AVC/BLS/bls-sign"
	MessagePassing "gossipnode/AVC/BuddyNodes/MessagePassing"
	BLS_Signer "gossipnode/AVC/BuddyNodes/MessagePassing/BLS_Signer"
	BLS_Verifier "gossipnode/AVC/BuddyNodes/MessagePassing/BLS_Verifier"
	"gossipnode/DB_OPs"
	"gossipnode/Security"
	"gossipnode/config"
	"gossipnode/config/settings"
	"gossipnode/internal/locking"

	"github.com/JupiterMetaLabs/avc/committee"
)

// lockingFromHeightFn reads consensus.locking_from_height; a seam for tests.
// Delegates to settings.LockingFromHeight so the read is defined once. (#7)
var lockingFromHeightFn = settings.LockingFromHeight

// headerBindingFromHeightFn reads consensus.header_binding_from_height; a seam
// for tests.
var headerBindingFromHeightFn = func() uint64 {
	if !settings.IsLoaded() {
		return 0
	}
	return settings.Get().Consensus.HeaderBindingFromHeight
}

// SetLockingFromHeightForTest makes the locking rule active from height from
// in other packages' tests and returns the previous value (0 = read the
// config). Not for production use.
func SetLockingFromHeightForTest(from uint64) uint64 {
	prev := lockingTestFrom
	lockingTestFrom = from
	if from == 0 {
		lockingFromHeightFn = settings.LockingFromHeight
	} else {
		lockingFromHeightFn = func() uint64 { return from }
	}
	return prev
}

var lockingTestFrom uint64

// thebeEnabledFn reads thebe.enabled; a seam for tests.
var thebeEnabledFn = func() bool {
	return settings.IsLoaded() && settings.Get().Thebe.Enabled
}

// LockingActive reports whether the locking rule governs height.
func LockingActive(height uint64) bool {
	return locking.Active(height, lockingFromHeightFn())
}

// ErrLockingNeedsCommitteeV2 is returned when a locked height would be checked
// without the seated, anchored committee the rule is defined over.
var ErrLockingNeedsCommitteeV2 = errors.New("locking: a locked height needs committee v2 with chain-anchored committees")

// VerifyCertResponse checks one certificate response for the block (height,
// blockHashHex, consensusHashHex) in the domain the height uses: a v3 vote
// below the locking height, a COMMIT at or above it (where only approvals
// count).
func VerifyCertResponse(r BLS_Signer.BLSresponse, chainID, height uint64, blockHashHex, consensusHashHex string, vote int8) error {
	if !LockingActive(height) {
		return BLS_Verifier.VerifyForBlock(r, chainID, height, blockHashHex, consensusHashHex, vote)
	}
	if vote != 1 {
		return errors.New("locking: only COMMIT signatures count toward a certificate at a locked height")
	}
	pub, sig := blsKeyBytes(r.PubKey), blsKeyBytes(r.Signature)
	if len(pub) == 0 || len(sig) == 0 {
		return errors.New("locking: empty key or signature")
	}
	return blssign.BLSVerify(pub, locking.CommitMessage(chainID, height, blockHashHex, consensusHashHex), sig)
}

// certAggregateMessage is the message every signer of a block's certificate
// signed: the v3 approval below the locking height, the COMMIT message at or
// above it. Used by the compact (aggregate) certificate.
func certAggregateMessage(chainID, height uint64, blockHashHex, consensusHashHex string) ([]byte, error) {
	if LockingActive(height) {
		return locking.CommitMessage(chainID, height, blockHashHex, consensusHashHex), nil
	}
	return BLS_Signer.CanonicalVoteMessageV3(chainID, height, blockHashHex, consensusHashHex, 1)
}

// lockingSelectCommittee is SelectCommittee; a seam for tests.
var lockingSelectCommittee = SelectCommittee

// LockingRoundContext is the RoundContext of (height, period) for a block
// whose parent hash is prevHash: what RoundContextForBlock returns for any
// block at that height and period, since its slot is its height
// (LiveSlotFor) and its period is stamped into it.
func LockingRoundContext(height, period uint64, prevHash []byte) RoundContext {
	return RoundContext{
		SelectionPeriod: SelectionPeriod(EpochForHeight(height)),
		EntropyEpoch:    committee.EntropyEpoch(EpochForSlot(LiveSlotFor(height))),
		PrevHash:        prevHash,
		Height:          height,
		Period:          period,
		Pi:              lockingRoundPi(height, period),
	}
}

// lockingRoundPi is the verified pi of (height, period) when seed v2 is
// active there (nil otherwise, or when this node has not seen it: selection
// then fails closed).
func lockingRoundPi(height, period uint64) []byte {
	if !SeedV2Active(height) {
		return nil
	}
	pi, err := CommitteePiFor(height, period)
	if err != nil {
		return nil
	}
	return pi
}

// LockingCommitteeSource returns the committees seated at the height whose
// parent hash is prevHash, as the locking package needs them: peer ID -> bound
// BLS key. Fails closed without committee v2 and an anchored period, or for
// a seat without a bound key.
func LockingCommitteeSource(prevHash []byte) locking.CommitteeSource {
	return func(height, period uint64) (locking.Committee, error) {
		if !CommitteeV2Enabled || !periodIsAnchored(EpochForHeight(height)) {
			return locking.Committee{}, ErrLockingNeedsCommitteeV2
		}
		seated, err := lockingSelectCommittee(LockingRoundContext(height, period, prevHash))
		if err != nil {
			return locking.Committee{}, err
		}
		out := locking.Committee{Members: make(map[string][]byte, len(seated))}
		for _, m := range seated {
			if len(m.BLSPub) == 0 {
				return locking.Committee{}, fmt.Errorf("locking: seat %s has no bound BLS key", m.PeerID)
			}
			out.Members[m.PeerID] = m.BLSPub
		}
		return out, nil
	}
}

// LockingVerifier checks prepare, commit and timeout certificates at the
// height whose parent hash is prevHash.
func LockingVerifier(prevHash []byte) locking.Verifier {
	return locking.Verifier{
		ChainID:   BLS_Signer.DomainChainID(),
		Committee: LockingCommitteeSource(prevHash),
		Verify:    blssign.BLSVerify,
		LearnPi:   LearnCommitteePi,
	}
}

// lockingParentFn reads the stored block below height; a seam for tests.
var lockingParentFn = func(height uint64) ([]byte, error) {
	if height == 0 {
		return nil, errors.New("locking: height 0 has no parent")
	}
	parent, err := DB_OPs.GetZKBlockByNumber(nil, height-1)
	if err != nil {
		return nil, fmt.Errorf("locking: read parent of %d: %w", height, err)
	}
	if parent == nil {
		return nil, fmt.Errorf("locking: parent of %d not stored", height)
	}
	return parent.BlockHash.Bytes(), nil
}

// LockingVerifierAt is LockingVerifier for the next height on this node's own
// chain: the parent is the stored block at height-1. A node that has not
// stored it cannot check the height's certificates and must not sign.
func LockingVerifierAt(height uint64) (locking.Verifier, error) {
	// Seed v2 (W2): committees come from pi, not the parent hash, so the
	// verifier needs no stored parent.
	if SeedV2Active(height) {
		return LockingVerifier(nil), nil
	}
	prev, err := lockingParentFn(height)
	if err != nil {
		return locking.Verifier{}, err
	}
	return LockingVerifier(prev), nil
}

// ValidateLockingConfig refuses a locking_from_height the rule cannot run at:
// it is defined over the seated committee of each round, so it needs
// committee v2 and a chain-anchored pool from that height on. 0 (off) always
// passes.
func ValidateLockingConfig() error {
	from := lockingFromHeightFn()
	if from == 0 {
		return nil
	}
	// The lock protects a block's BlockHash so a deviating sequencer cannot get
	// two blocks certified at one height. BlockHash only covers the header
	// (coinbase, zkvm address, timestamp) once header binding is active
	// (consensus.header_binding_from_height, Security/header_binding.go). Below
	// that height two blocks with the same transactions but different headers
	// share a BlockHash, so the lock cannot tell them apart and both could be
	// certified at one height — the divergence the rule exists to prevent.
	// Locking therefore must not start before header binding, and header
	// binding must itself be on.
	hb := headerBindingFromHeightFn()
	if hb == 0 {
		return fmt.Errorf("consensus.locking_from_height %d needs header binding on (consensus.header_binding_from_height is 0): the lock protects BlockHash, which does not cover the header until header binding is active", from)
	}
	if from < hb {
		return fmt.Errorf("consensus.locking_from_height %d is below consensus.header_binding_from_height %d: the lock would govern heights whose BlockHash does not yet cover the header", from, hb)
	}
	if !CommitteeV2Enabled {
		return fmt.Errorf("consensus.locking_from_height %d needs committee v2 (JMDN_COMMITTEE_V2)", from)
	}
	if !thebeEnabledFn() {
		// The member ledger and the certificate verifier are wired only with
		// ThebeDB; without them every locked-height request would be refused.
		return fmt.Errorf("consensus.locking_from_height %d needs thebe.enabled (the locking ledger is stored there)", from)
	}
	if !periodIsAnchored(EpochForHeight(from)) {
		return fmt.Errorf("consensus.locking_from_height %d is before the first chain-anchored selection period (consensus.committee_anchor_activation_height)", from)
	}
	return nil
}

// VerifyLockedBody checks a block body fetched from a peer against the
// prepare certificate pqc it must be the body of, before the sequencer
// proposes it again: at pqc's height, on parent prevHash, with
// transactions and header hashing to pqc's block hash, and with consensus
// fields that match its own consensus hash.
//
// The copy's period and consensus hash are NOT required to be pqc's: a member
// keeps one copy per block hash, the latest proposal of it, so after the block
// was proposed again at a later period every member returns that later copy.
// Only the round fields differ between the two (Sequencer.ClearRoundFields
// clears them before proposing again), and the caller keeps a body only when
// f+1 members return the same content.
func VerifyLockedBody(b *config.ZKBlock, prevHash []byte, pqc *locking.PQC) error {
	if b == nil || pqc == nil {
		return errors.New("locking: no block or no prepare certificate")
	}
	if b.BlockNumber != pqc.Height {
		return fmt.Errorf("locking: fetched block is at height %d, want %d", b.BlockNumber, pqc.Height)
	}
	if !locking.SameBlockHash(b.BlockHash.Hex(), pqc.BlockHash) {
		return fmt.Errorf("locking: fetched block is %s, want %s", b.BlockHash.Hex(), pqc.BlockHash)
	}
	// The parent is checked here, not through the certificate's consensus
	// hash (which the copy need not carry), so it is required.
	if len(prevHash) == 0 {
		return errors.New("locking: the height's parent hash is needed to check a fetched block")
	}
	if !bytes.Equal(b.PrevHash.Bytes(), prevHash) {
		return fmt.Errorf("locking: fetched block's parent is %s, want %x", b.PrevHash.Hex(), prevHash)
	}
	if r := checkBodyBinding(b); r != nil {
		return fmt.Errorf("locking: fetched block body does not match its hash: %s: %w", r.reason, r.err)
	}
	if r := checkConsensusBinding(b); r != nil {
		return fmt.Errorf("locking: fetched block's consensus fields do not match its consensus hash: %s: %w", r.reason, r.err)
	}
	// Handover §9 Q1: the body must carry the consensus fields of the proposal
	// the certificate was formed on (it may be a later re-proposal of it,
	// which keeps them and differs only in the period), so the next
	// re-proposal can keep them too.
	if err := CheckReproposalFields(b, pqc); err != nil {
		return fmt.Errorf("locking: fetched block: %w", err)
	}
	return nil
}

// CheckReproposalFields enforces handover §9 Q1 (W2 item 7): a block
// re-proposed at a later period under the inherit rule must keep every
// consensus field of the proposal its prepare certificate high was formed
// on, changing only the period. With the period set back to the
// certificate's, its consensus hash must then be exactly the certificate's:
// any other changed field (slot, reveals, parent certificate, fee split,
// committee anchor, VDF proof) changes that hash. The fee split and header
// fields are in the consensus hash only at header-bound heights; every locked
// height is one (ValidateLockingConfig requires header binding at or before
// locking_from_height).
func CheckReproposalFields(proposal *config.ZKBlock, high *locking.PQC) error {
	if proposal == nil || high == nil {
		return errors.New("locking: no proposal or no prepare certificate")
	}
	if !locking.SameBlockHash(proposal.BlockHash.Hex(), high.BlockHash) {
		return fmt.Errorf("locking: re-proposal is %s, the certificate names %s", proposal.BlockHash.Hex(), high.BlockHash)
	}
	cp := *proposal
	cp.Period = high.Period
	if got := Security.RecomputeBlockHashWithConsensusFields(&cp); !strings.EqualFold(got.Hex(), high.ConsensusHash) {
		return fmt.Errorf("locking: re-proposal at period %d changes consensus fields other than the period (consensus hash at the certificate's period %d is %s, the certificate's is %s)",
			proposal.Period, high.Period, got.Hex(), high.ConsensusHash)
	}
	return nil
}

func init() {
	MessagePassing.SetReproposalCheck(CheckReproposalFields)
}
