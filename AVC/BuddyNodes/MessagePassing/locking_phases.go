package MessagePassing

// Committee locking rule (internal/locking, docs/finality.md §4) on the buddy
// side. From consensus.locking_from_height on, a vote-result request carries a
// phase:
//
//   - "prepare": the usual vote-result flow (local block, CRDT tally). An
//     approval is signed as PREPARE, after the locking ledger allows it: for a
//     period above 0 the request must carry a verified TC(period-1), and a
//     locked member prepares another block only when that TC carries a higher
//     prepare certificate than its lock.
//   - "commit": carries a prepare certificate. It is verified against the
//     committee seated for its (height, period); the ledger locks on it
//     (durably) and the member signs COMMIT. A quorum of COMMITs is the block
//     certificate.
//   - "timeout": carries the height, the period and (above period 0) a
//     verified TC(period-1). The member signs TIMEOUT with the highest prepare
//     certificate it holds and signs nothing more at that period.
//
// A request without a phase is refused at a locked height, and a phased
// request is refused below it, so the two rules never mix at one height.

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"gossipnode/AVC/BuddyNodes/MessagePassing/BLS_Signer"
	"gossipnode/config"
	AVCStruct "gossipnode/config/PubSubMessages"
	"gossipnode/config/settings"
	"gossipnode/internal/locking"
	"gossipnode/internal/sequencerid"
	"gossipnode/metrics"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
)

// Phases of a vote-result request at a locked height.
const (
	PhasePrepare = "prepare"
	PhaseCommit  = "commit"
	PhaseTimeout = "timeout"
	// PhaseBody asks for this node's copy of a proposal it received, by
	// block hash: a sequencer that must propose a locked block again and does
	// not hold its body fetches it from the members who prepared it.
	PhaseBody = "body"
)

// lockingFromHeightFn reads consensus.locking_from_height; a seam for tests.
// Delegates to settings.LockingFromHeight so the read is defined once. (#7)
var lockingFromHeightFn = settings.LockingFromHeight

// lockingActiveAt reports whether the locking rule governs height.
func lockingActiveAt(height uint64) bool {
	return locking.Active(height, lockingFromHeightFn())
}

// lockingLedger is this member's locking ledger; a variable so tests can use
// a fresh one.
var lockingLedger = locking.Default

// lockingVerifierAt returns the certificate verifier for a height on this
// node's own chain. Set at startup (SetLockingVerifier) by a package that can
// reach the committee (messaging imports this package, so it cannot be called
// from here directly). Unset: every locked-height request is refused.
var lockingVerifierAt func(height uint64) (locking.Verifier, error)

// SetLockingVerifier wires the committee certificate verifier. Call once at
// startup.
func SetLockingVerifier(fn func(height uint64) (locking.Verifier, error)) {
	lockingVerifierAt = fn
}

// lockingRequesterOK refuses a locking request from anyone but the known
// sequencer. Without a known sequencer (no config pin, no seed snapshot)
// every committee member may request vote results, and one of them could
// time members out of period after period; the rule needs the pin.
func lockingRequesterOK(remote peer.ID) error {
	ok, enforced := lockingAuthorizeSender(remote.String(), true)
	if !enforced {
		return refusedFor(metrics.RefusalNoSequencerPin, errors.New("locking requests need a known sequencer (consensus.sequencer_pinned_peer_id or the seed snapshot)"))
	}
	if !ok {
		return refusedFor(metrics.RefusalNotSequencer, fmt.Errorf("locking requests are accepted only from the sequencer, not %s", remote))
	}
	return nil
}

// lockingAuthorizeSender is sequencerid.AuthorizeSender; a seam for tests.
var lockingAuthorizeSender = sequencerid.AuthorizeSender

// lockingLocalBlock returns this node's own copy of the proposal with hash
// blockHash (nil if it has none); a seam for tests.
var lockingLocalBlock = func(blockHash string) *config.ZKBlock {
	cm := AVCStruct.LookupConsensusMessageByBlockHash(blockHash)
	if cm == nil {
		// The cache is keyed by the block's own hex; a certificate may carry
		// the same hash in another case.
		if lower := strings.ToLower(strings.TrimSpace(blockHash)); lower != blockHash {
			cm = AVCStruct.LookupConsensusMessageByBlockHash(lower)
		}
	}
	if cm == nil || cm.ZKBlock == nil {
		return nil
	}
	if !locking.SameBlockHash(cm.ZKBlock.BlockHash.Hex(), blockHash) {
		return nil
	}
	return cm.ZKBlock
}

// lockingSign signs one locking message; a seam for tests.
var lockingSign = BLS_Signer.SignLockingMessage

// lockingRequest is the locking part of a vote-result request.
type lockingRequest struct {
	Phase  string       `json:"phase,omitempty"`
	Period uint64       `json:"period,omitempty"` // timeout: the period timed out of
	TC     *locking.TC  `json:"tc,omitempty"`     // prepare / timeout above period 0: TC(period-1)
	PQC    *locking.PQC `json:"pqc,omitempty"`    // commit
}

func lockingVerifier(height uint64) (locking.Verifier, error) {
	if lockingVerifierAt == nil {
		return locking.Verifier{}, errors.New("locking verifier not wired")
	}
	return lockingVerifierAt(height)
}

// verifiedTC checks the TC a prepare or timeout at (height, period) must
// carry and returns its highest prepare certificate. Period 0 needs none.
func verifiedTC(v locking.Verifier, height, period uint64, tc *locking.TC) (*locking.PQC, error) {
	if period == 0 {
		return nil, nil
	}
	if tc == nil {
		return nil, fmt.Errorf("period %d needs the timeout certificate of period %d", period, period-1)
	}
	if tc.Height != height || tc.Period != period-1 {
		return nil, fmt.Errorf("timeout certificate is for h=%d p=%d, need h=%d p=%d", tc.Height, tc.Period, height, period-1)
	}
	return v.VerifyTC(tc)
}

// lockingPrepare decides and signs a PREPARE for the block (blockHash,
// consensusHash) at (height, period). The caller has already validated the
// block and established an approval.
func lockingPrepare(height, period uint64, blockHash, consensusHash string, tc *locking.TC) (resp BLS_Signer.BLSresponse, err error) {
	defer observeMemberPhase(metrics.LockingPhasePrepare, time.Now(), &err)
	if limit := config.MaxPeriodAt(height); period > limit {
		return BLS_Signer.BLSresponse{}, refusedFor(metrics.RefusalPeriodCap, fmt.Errorf("period %d exceeds the cap %d", period, limit))
	}
	v, err := lockingVerifier(height)
	if err != nil {
		return BLS_Signer.BLSresponse{}, refusedFor(metrics.RefusalVerifier, err)
	}
	high, err := verifiedTC(v, height, period, tc)
	if err != nil {
		return BLS_Signer.BLSresponse{}, refusedFor(metrics.RefusalBadCertificate, err)
	}
	// Handover §9 Q1: re-proposing the block the timeout certificate carries
	// must keep every consensus field but the period.
	if high != nil && locking.SameBlockHash(high.BlockHash, blockHash) {
		if err := checkReproposal(blockHash, high); err != nil {
			return BLS_Signer.BLSresponse{}, refusedFor(metrics.RefusalFieldsChanged, err)
		}
	}
	if r := lockingLedger.Prepare(height, period, blockHash, consensusHash, tc, high); r != locking.None {
		return BLS_Signer.BLSresponse{}, refusedFor(ledgerReason(r), fmt.Errorf("prepare refused: %s", r))
	}
	resp, err = lockingSign(locking.PrepareMessage(v.ChainID, height, period, blockHash, consensusHash))
	if err != nil {
		return resp, refusedFor(metrics.RefusalSignFailed, err)
	}
	return resp, nil
}

// lockingCommit verifies pqc, locks on it and signs the COMMIT.
func lockingCommit(pqc *locking.PQC) (resp BLS_Signer.BLSresponse, err error) {
	defer observeMemberPhase(metrics.LockingPhaseCommit, time.Now(), &err)
	if pqc == nil {
		return BLS_Signer.BLSresponse{}, refusedFor(metrics.RefusalBadCertificate, errors.New("commit request carries no prepare certificate"))
	}
	if !lockingActiveAt(pqc.Height) {
		return BLS_Signer.BLSresponse{}, refusedFor(metrics.RefusalNotLocking, fmt.Errorf("height %d is not under the locking rule", pqc.Height))
	}
	if limit := config.MaxPeriodAt(pqc.Height); pqc.Period > limit {
		return BLS_Signer.BLSresponse{}, refusedFor(metrics.RefusalPeriodCap, fmt.Errorf("period %d exceeds the cap %d", pqc.Period, limit))
	}
	v, err := lockingVerifier(pqc.Height)
	if err != nil {
		return BLS_Signer.BLSresponse{}, refusedFor(metrics.RefusalVerifier, err)
	}
	if err := v.VerifyPQC(pqc); err != nil {
		return BLS_Signer.BLSresponse{}, refusedFor(metrics.RefusalBadCertificate, err)
	}
	// Commit only on a proposal this node itself received, at the period and
	// with the consensus fields the certificate names.
	local := lockingLocalBlock(pqc.BlockHash)
	if local == nil {
		return BLS_Signer.BLSresponse{}, refusedFor(metrics.RefusalNoLocalBlock, fmt.Errorf("no local copy of block %s", pqc.BlockHash))
	}
	if local.BlockNumber != pqc.Height || local.Period != pqc.Period || !strings.EqualFold(local.ConsensusHashHex(), pqc.ConsensusHash) {
		return BLS_Signer.BLSresponse{}, refusedFor(metrics.RefusalProposalMismatch, fmt.Errorf("prepare certificate h=%d p=%d does not match the local proposal h=%d p=%d", pqc.Height, pqc.Period, local.BlockNumber, local.Period))
	}
	if r := lockingLedger.Commit(pqc.Height, pqc.Period, pqc); r != locking.None {
		return BLS_Signer.BLSresponse{}, refusedFor(ledgerReason(r), fmt.Errorf("commit refused: %s", r))
	}
	resp, err = lockingSign(locking.CommitMessage(v.ChainID, pqc.Height, pqc.BlockHash, pqc.ConsensusHash))
	if err != nil {
		return resp, refusedFor(metrics.RefusalSignFailed, err)
	}
	holdCommitReplyForTest()
	return resp, nil
}

// lockingTimeout verifies the TC that lets this member time out of
// (height, period), records the timeout and signs it.
func lockingTimeout(self string, height, period uint64, tc *locking.TC) (to locking.Timeout, err error) {
	defer observeMemberPhase(metrics.LockingPhaseTimeout, time.Now(), &err)
	if !lockingActiveAt(height) {
		return locking.Timeout{}, refusedFor(metrics.RefusalNotLocking, fmt.Errorf("height %d is not under the locking rule", height))
	}
	if limit := config.MaxPeriodAt(height); period > limit {
		return locking.Timeout{}, refusedFor(metrics.RefusalPeriodCap, fmt.Errorf("period %d exceeds the cap %d", period, limit))
	}
	v, err := lockingVerifier(height)
	if err != nil {
		return locking.Timeout{}, refusedFor(metrics.RefusalVerifier, err)
	}
	// Without a TC the ledger answers only a repeat of a timeout already
	// recorded (a sequencer rebuilding its certificates after a restart).
	var high *locking.PQC
	if tc != nil {
		if high, err = verifiedTC(v, height, period, tc); err != nil {
			return locking.Timeout{}, refusedFor(metrics.RefusalBadCertificate, err)
		}
	}
	report, r := lockingLedger.Timeout(height, period, tc, high)
	if r != locking.None {
		return locking.Timeout{}, refusedFor(ledgerReason(r), fmt.Errorf("timeout refused: %s", r))
	}
	resp, err := lockingSign(locking.TimeoutMessage(v.ChainID, height, period, report))
	if err != nil {
		return locking.Timeout{}, refusedFor(metrics.RefusalSignFailed, err)
	}
	sig, err := hex.DecodeString(resp.Signature)
	if err != nil {
		return locking.Timeout{}, refusedFor(metrics.RefusalSignFailed, fmt.Errorf("timeout signature: %w", err))
	}
	return locking.Timeout{Signer: self, Height: height, Period: period, HighPQC: report, Sig: sig}, nil
}

// refusalError tags a member's refusal with its jmdn_locking_refusals_total
// reason (W1). Its text is the wrapped error's, unchanged, so what the
// sequencer receives is the same as before.
type refusalError struct {
	reason string
	err    error
}

func (e *refusalError) Error() string { return e.err.Error() }
func (e *refusalError) Unwrap() error { return e.err }

func refusedFor(reason string, err error) error { return &refusalError{reason: reason, err: err} }

// refusalReason is err's tagged reason, or "other".
func refusalReason(err error) string {
	var re *refusalError
	if errors.As(err, &re) {
		return re.reason
	}
	return metrics.RefusalOther
}

// ledgerReason maps a ledger refusal to its reason label (the Refusal's own
// name), "other" for anything not in the fixed list.
func ledgerReason(r locking.Refusal) string {
	name := r.String()
	for _, known := range metrics.LockingRefusalReasons {
		if name == known {
			return name
		}
	}
	return metrics.RefusalOther
}

// countEarlyRefusal counts a refusal written before a phase function ran
// (the requester check, the body phase, a malformed request). The phase
// functions count their own refusals, so their errors never come here.
func countEarlyRefusal(phase string, err error) {
	metrics.LockingRefusalsTotal.WithLabelValues(metrics.LockingPhaseLabel(phase), refusalReason(err)).Inc()
}

// observeMemberPhase times one locking request on this member and counts it
// as refused when *errp is set.
func observeMemberPhase(phase string, start time.Time, errp *error) {
	metrics.LockingPhaseSeconds.WithLabelValues(phase, metrics.LockingRoleMember).Observe(time.Since(start).Seconds())
	if errp != nil && *errp != nil {
		metrics.LockingRefusalsTotal.WithLabelValues(phase, refusalReason(*errp)).Inc()
	}
}

// writeLockingResult answers a locking request with data under the usual
// response envelope.
func writeLockingResult(s network.Stream, listenerNode *AVCStruct.BuddyNode, data map[string]interface{}) {
	payload, err := json.Marshal(data)
	if err != nil {
		writeRawError(s, `{"error":"marshal locking result failed","vote_result":0}`, config.Delimiter)
		return
	}
	response := AVCStruct.NewMessageBuilder(nil).
		SetSender(listenerNode.PeerID).
		SetMessage(string(payload)).
		SetTimestamp(time.Now().UTC().Unix()).
		SetACK(AVCStruct.NewACKBuilder().True_ACK_Message(listenerNode.PeerID, config.Type_ACK_True))
	raw, err := json.Marshal(response)
	if err != nil {
		writeRawError(s, `{"error":"marshal locking response failed","vote_result":0}`, config.Delimiter)
		return
	}
	_, _ = s.Write(append(raw, config.Delimiter))
	_ = s.CloseWrite()
}

// writeLockingRefusal answers a refused locking request. No signature.
func writeLockingRefusal(s network.Stream, phase string, err error) {
	msg, _ := json.Marshal(map[string]interface{}{"error": err.Error(), "vote_result": 0, "phase": phase})
	writeRawError(s, string(msg), config.Delimiter)
}

// handleLockingCommit answers a "commit" request.
func handleLockingCommit(s network.Stream, listenerNode *AVCStruct.BuddyNode, req lockingRequest) {
	if err := lockingRequesterOK(s.Conn().RemotePeer()); err != nil {
		countEarlyRefusal(PhaseCommit, err)
		writeLockingRefusal(s, PhaseCommit, err)
		return
	}
	resp, err := lockingCommit(req.PQC)
	if err != nil {
		writeLockingRefusal(s, PhaseCommit, err)
		return
	}
	resp.SetPeerID(listenerNode.PeerID.String())
	writeLockingResult(s, listenerNode, map[string]interface{}{"phase": PhaseCommit, "result": 1, "bls": resp})
}

// handleLockingBody answers a "body" request with this node's own copy of
// the proposal blockHash at a locked height. The sequencer checks the body
// against the hash before using it.
func handleLockingBody(s network.Stream, listenerNode *AVCStruct.BuddyNode, blockHash string) {
	if err := lockingRequesterOK(s.Conn().RemotePeer()); err != nil {
		countEarlyRefusal(PhaseBody, err)
		writeLockingRefusal(s, PhaseBody, err)
		return
	}
	local := lockingLocalBlock(blockHash)
	if local == nil {
		err := refusedFor(metrics.RefusalNoLocalBlock, fmt.Errorf("no local copy of block %s", blockHash))
		countEarlyRefusal(PhaseBody, err)
		writeLockingRefusal(s, PhaseBody, err)
		return
	}
	if !lockingActiveAt(local.BlockNumber) {
		err := refusedFor(metrics.RefusalNotLocking, fmt.Errorf("height %d is not under the locking rule", local.BlockNumber))
		countEarlyRefusal(PhaseBody, err)
		writeLockingRefusal(s, PhaseBody, err)
		return
	}
	writeLockingResult(s, listenerNode, map[string]interface{}{"phase": PhaseBody, "result": 1, "block": local})
}

// handleLockingTimeout answers a "timeout" request.
func handleLockingTimeout(s network.Stream, listenerNode *AVCStruct.BuddyNode, height uint64, req lockingRequest) {
	if err := lockingRequesterOK(s.Conn().RemotePeer()); err != nil {
		countEarlyRefusal(PhaseTimeout, err)
		writeLockingRefusal(s, PhaseTimeout, err)
		return
	}
	to, err := lockingTimeout(listenerNode.PeerID.String(), height, req.Period, req.TC)
	if err != nil {
		writeLockingRefusal(s, PhaseTimeout, err)
		return
	}
	writeLockingResult(s, listenerNode, map[string]interface{}{"phase": PhaseTimeout, "result": 0, "timeout": to})
}

// reproposalCheck is messaging.CheckReproposalFields (installed by messaging,
// which imports this package): a re-proposal keeps every consensus field of
// the certificate's proposal except the period.
var reproposalCheck func(proposal *config.ZKBlock, high *locking.PQC) error

// SetReproposalCheck installs the handover §9 Q1 check (messaging, at init).
func SetReproposalCheck(fn func(proposal *config.ZKBlock, high *locking.PQC) error) {
	reproposalCheck = fn
}

// checkReproposal applies the Q1 check to this node's own copy of the
// proposal. Fails closed: without the copy or the check, nothing is signed.
func checkReproposal(blockHash string, high *locking.PQC) error {
	if reproposalCheck == nil {
		return errors.New("re-proposal field check not wired")
	}
	local := lockingLocalBlock(blockHash)
	if local == nil {
		return fmt.Errorf("no local copy of block %s", blockHash)
	}
	return reproposalCheck(local, high)
}
