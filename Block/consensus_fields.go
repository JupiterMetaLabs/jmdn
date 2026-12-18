package Block

// M2b producer-side wiring (Architecture §8, Low-Level-Design §2) +
// VDF-Implementation-Handoff.md §6's corrected attachment point: the six AVC
// consensus fields get set HERE, inside jmdn, right before consensus.Start -
// not in JMDT-Sequencer-Orchestrator (verified earlier this session: block
// gossip uses config.ZKBlock's own JSON tags, bypassing the orchestrator's
// proto entirely, so attaching fields here is both sufficient and the only
// place that actually matters).
//
// Call attachAVCConsensusFields(&block) (or attachAVCConsensusFields(block)
// if already a pointer) exactly once, after all other block validation has
// passed and immediately before Sequencer.NewConsensus/.Start - see the two
// call sites in Server.go and grpc_server.go.

import (
	"fmt"
	"strings"

	"gossipnode/Security"
	"gossipnode/Sequencer"
	"gossipnode/config"
	"gossipnode/config/settings"
	"gossipnode/messaging"

	"github.com/ethereum/go-ethereum/common"
)

// attachAVCConsensusFields sets the two fields that already have a real, live
// source (Slot, Period - from this morning's M0.1/M3 work) and computes the
// SEPARATE ConsensusHash that cryptographically binds all six consensus fields
// plus transaction contents.
//
// CORRECTED 2026-09-15. This comment previously said the function "recomputes
// BlockHash ... This OVERWRITES whatever BlockHash the caller supplied", and
// that it did so "only when the M2b rollout flag is on". Both halves were
// wrong, and had been for some time:
//
//   - BlockHash is NEVER written here. It stays the orchestrator-submitted,
//     transactions-only identity. Rebinding it broke every tx-only validator
//     (Security.CheckZKBlockValidation, messaging.checkBodyBinding, the AVC
//     structural validator) and the vote, all of which recompute the tx-only
//     hash — see the block comment at the ConsensusHash assignment below.
//   - There is no rollout flag on this path. The consensus-fields digest is
//     computed unconditionally on every proposed block, and the v2/v3 preimage
//     flag it once referred to was removed with the v3 format freeze.
//
// The binding lives in the separate ConsensusHash field, which the committee's
// v4 vote signs over and messaging.checkConsensusBinding recomputes and
// enforces on the receive path.
//
// RandaoReveals is now populated — CHANGED 2026-08-20. It was previously left
// at zero with the note "the entropy-committee reveal pipeline (M4) is not
// built yet, so there is no real value to put in them." M4's reveal mechanism
// now exists (Architecture §4.3 Decision A: deterministic signatures, BLS from the A-2 cut-over),
// and messaging.RevealsForBlock supplies the real, already-verified values.
//
// This assignment was THE missing link in the entropy pipeline. Every stage
// downstream of it — fold, finalise, VDF seal — was wired and tested, but no
// code anywhere assigned block.RandaoReveals, so every block shipped empty,
// every epoch saw 0 of m reveals, and Rule 1 sent every single epoch to
// fallback. Nothing downstream could have detected that as an anomaly, because
// "no reveals arrived" is exactly what a fully-censored epoch looks like.
//
// RevealsForBlock returns nil outside the reveal window [E*N, E*N+K), so this
// is a no-op on the large majority of blocks (47 of every 50 at N=50, K=3),
// and it is ordered by peer ID so two nodes assembling from the same inbox
// produce byte-identical lists — required once M2b hashes the reveal array in
// order.
//
// VdfProof and SeedEpoch are now populated — CHANGED (VDF pipeline
// completion pass). They are attached ONLY on the epoch-boundary block
// (block.Slot == messaging.EpochBoundarySlot(epoch), §7.2) via
// Sequencer.SealerResultFor; every other block leaves them at zero, same
// style as RandaoReveals outside its reveal window (a silent no-op by
// design, not an error). On the boundary block itself, a proof that is not
// yet ready fails closed (Sequencer.ErrVDFProofNotReady) rather than
// proposing with a missing/zero entropy value for its own epoch — see
// Sequencer.SealerResultFor's doc comment.
//
// VotingSnapshotEpoch remains deliberately zero: the voting-snapshot
// checkpoint pointer (M9) is not built. Leaving it zero is honest — M2b's
// hash still covers it, so a relay cannot turn a zero into a nonzero. Do not
// synthesize a placeholder value to make it look populated.
// attachAVCConsensusFields now returns an error, checked FIRST and fail-closed
// (docs/COMMITTEE-SNAPSHOT-FREEZE-TODO.md item 8): a node whose slot/epoch
// clock has not been recovered from its own committed history (see
// messaging.RecoverSlotStoreAtStartup / SlotStoreReady) must not PROPOSE
// either, not only vote: a node that cannot read its own committed tip has no
// business stamping consensus fields onto a block. block.Slot below is the
// block number (messaging.LiveSlotFor), the rule every verifier enforces.
// Mirrors the vote-side gate in
// AVC/BuddyNodes/MessagePassing/consensus_sync_gate.go's consensusVoteReady;
// same knob (messaging.EnforceSlotRecoveryGate), so one env var controls both.
func attachAVCConsensusFields(block *config.ZKBlock) error {
	if messaging.EnforceSlotRecoveryGate && !messaging.SlotStoreReady() {
		return fmt.Errorf("attachAVCConsensusFields: SlotStore not recovered — refusing to propose block %d until this node's slot/epoch clock is confirmed consistent with its committed history", block.BlockNumber)
	}
	// Committee locking rule: if the height is locked on a block, the only
	// proposal that can be certified is that block, so propose it instead of
	// the submitted one and tell the orchestrator the submitted transactions
	// did not land.
	// supersededReport, when set, tells the orchestrator the submitted block was
	// superseded by the locked one. It is sent only at the end of this function,
	// once the locked block is fully assembled and about to be proposed — never
	// here, before adoption, because a failure in a later assembly step (fee
	// split, committee anchor, VDF) would otherwise report the submitted block
	// superseded while the locked block is never proposed, and a retry of the
	// same submitted block would report it twice. (#4)
	var supersededReport func()
	if messaging.LockingActive(block.BlockNumber) {
		locked, err := lockedProposalFn(block.BlockNumber, block.PrevHash.Bytes())
		if err != nil {
			return fmt.Errorf("attachAVCConsensusFields: %w", err)
		}
		if locked != nil {
			if !strings.EqualFold(locked.BlockHash.Hex(), block.BlockHash.Hex()) {
				submitted := *block
				lockedHash := locked.BlockHash.Hex()
				supersededReport = func() {
					// Reported when the round ends (Sequencer.flushSupersededReports),
					// after the submit call has returned.
					lockedRejectionFn(&submitted, lockedHash)
				}
			}
			// Handover §9 Q1 (W2 item 7): a re-proposal of the locked block
			// keeps every consensus field of the proposal it was locked on and
			// changes only the period. Members refuse anything else
			// (MessagePassing lockingPrepare), so the round fields are not
			// rebuilt here, also when the submitted block is the locked one.
			adoptLockedBlock(block, locked)
			block.Period = messaging.DefaultProposerPeriods.PeriodFor(block.BlockNumber)
			// W2 seed v2: the new period's pi (the locked copy carried its own
			// period's, cleared by adoptLockedBlock). Not in the ConsensusHash.
			if err := messaging.StampCommitteePi(block); err != nil {
				return fmt.Errorf("attachAVCConsensusFields: %w", err)
			}
			block.ConsensusHash = Security.RecomputeBlockHashWithConsensusFields(block)
			if supersededReport != nil {
				supersededReport()
			}
			return nil
		}
	}
	block.Slot = messaging.LiveSlotFor(block.BlockNumber)
	// R3: the proposer's own retry counter; it moves up after each failed
	// round at this height (Sequencer.BroadcastAndProcessBlock). Verifiers
	// read Period from the block, never from this counter.
	//
	// The locked height's period was already resumed above: at a locked height
	// lockedProposalFn (Sequencer.LockedProposal) calls ResumeLockingPeriod as
	// its first step, before this read, so a second explicit call here was
	// redundant and has been removed. (#10)
	block.Period = messaging.DefaultProposerPeriods.PeriodFor(block.BlockNumber)
	// W2 seed v2: pi for this height and period (messaging/committee_pi.go).
	// Not in the ConsensusHash, so its place relative to the hash is free.
	if err := messaging.StampCommitteePi(block); err != nil {
		return fmt.Errorf("attachAVCConsensusFields: %w", err)
	}
	// F-6 / messaging.checkConsensusBinding: that check rejects a block whose
	// Period is nonzero with a still-zero ConsensusHash - the invariant this
	// function must uphold is that EVERY early return between here and the
	// ConsensusHash assignment below reaches a caller that refuses to
	// propose (Block/Server.go, Block/grpc_server.go both do). A future
	// early return that logs-and-continues instead, or a new caller that
	// does not treat a non-nil error as fatal, would ship a block every
	// other node now rejects. checkConsensusBinding is not itself gated by
	// any rollout flag.
	block.RandaoReveals = messaging.RevealsForBlock(block.Slot)
	// B1 (Architecture §4.2a, §10 decision 10) — attach the PREVIOUS block's
	// commit certificate when this block's parent sits in the epoch's fallback
	// fold window. Nil on ~90% of blocks and whenever JMDN_AVC_AGG_CERT is off.
	// It must be the parent's, not this block's: the buddies sign THIS block's
	// hash, so its own certificate cannot be an input to that hash.
	if block.BlockNumber > 0 {
		block.PrevAggCert = messaging.CertificateForBlockAssembly(block.Slot, block.BlockNumber-1)
	}

	// R4 (buddy staking rewards, docs/STAKING-REWARDS-DESIGN.md §4) — populate
	// FeeRecipients from the PREVIOUS block's certifiers (block.PrevAggCert, set
	// just above), each weighted by its bound reward address's balance at the
	// parent (N-1) committed state. Gated OFF by default: with
	// consensus.reward_split_enabled false this is a no-op and the block keeps
	// empty FeeRecipients (single-coinbase credit, byte-identical to today). The
	// recipients are a PURE FUNCTION of already-agreed inputs (parent certifiers,
	// the authenticated reward-address map, parent-state balances, the fleet-uniform
	// StakeWeight constants), and every node recomputes+validates them on receive
	// (R5), so the sequencer has no freedom over the split. FAIL CLOSED: any error
	// (unset reward source, balance read, invalid bound address) aborts the block
	// build rather than proposing a wrong/half split.
	// Guard settings.Get() with IsLoaded() (it panics before Load()) so this stays
	// robust to init order and so unit tests that exercise attachAVCConsensusFields
	// without loading config still see reward-split OFF (default) — byte-identical.
	if settings.IsLoaded() && settings.Get().Consensus.RewardSplitEnabled {
		// Reward the PREVIOUS block's certifiers, sourced from that block's
		// persisted committee certificate (present on every certified block) — NOT
		// block.PrevAggCert, which only exists in the entropy fold window when
		// JMDN_AVC_AGG_CERT is on. This makes the split fire on EVERY block. R5
		// (messaging.checkFeeRecipients) recomputes from the identical source.
		signers, serr := messaging.PrevBlockCertSigners(block.BlockNumber - 1)
		if serr != nil {
			return fmt.Errorf("attachAVCConsensusFields: reading prev-block certifiers for block %d: %w", block.BlockNumber, serr)
		}
		recipients, err := messaging.ExpectedFeeRecipients(block.BlockNumber, signers)
		if err != nil {
			return fmt.Errorf("attachAVCConsensusFields: deriving fee recipients for block %d: %w", block.BlockNumber, err)
		}
		block.FeeRecipients = recipients
	}

	epoch := messaging.EpochForSlot(block.Slot)

	// Committee-snapshot anchor (docs/COMMITTEE-SNAPSHOT-FREEZE-TODO.md items
	// 1/6/8) — empty unless JMDN_COMMITTEE_SNAPSHOT_ANCHOR is on AND this
	// block's slot's epoch has already been frozen (messaging's
	// maybeFreezeUpcomingSnapshot, called from the commit hooks). Repeated on
	// every block of the epoch once frozen, not just one boundary block, so
	// a rejoining node can recover it from whichever block it happens to sync
	// to first, not one specific block that might be missed.
	//
	// W1 (messaging/committee_anchor.go): once the chain-anchored pool is
	// configured, CommitteeSnapshotHash means something stricter - it is set
	// ONLY on anchor heights, together with the seed-signed snapshot body that
	// defines the next selection period's pool. The older hash-only anchor
	// above is refused at startup when this is on (ValidateCommitteeAnchorConfig).
	if messaging.CommitteeAnchoringEnabled() {
		body, hash, aerr := messaging.BuildCommitteeAnchor(block.BlockNumber, block.Timestamp)
		if aerr != nil {
			return fmt.Errorf("attachAVCConsensusFields: committee anchor for block %d: %w", block.BlockNumber, aerr)
		}
		block.CommitteeSnapshotAnchor = body
		block.CommitteeSnapshotHash = hash
	} else if h, ok := messaging.FrozenCommitteeSnapshotHashFor(epoch); ok {
		block.CommitteeSnapshotHash = h[:]
	}

	// VDF proof attachment (VDF-Implementation-Handoff.md §6) — only on the
	// epoch-boundary block. Off-boundary blocks leave VdfProof/SeedEpoch at
	// zero (see the header comment above); this is not an error.
	// Bootstrap epochs (consensus.entropy_bootstrap, Sequencer/beacon_bootstrap.go)
	// have config-pinned entropy and no sealer, hence no proof: their boundary
	// block deliberately leaves VdfProof/SeedEpoch at zero on every node.
	// Stage 1 (no pipeline installed) never seals, so it never demands a proof:
	// requiring one there halted the chain at the first slot divisible by N.
	// Stage 2 keeps the fail-closed rule unchanged.
	if Sequencer.VDFPipelineInstalled() &&
		block.Slot == messaging.EpochBoundarySlot(epoch) && !Sequencer.IsBootstrapEpoch(epoch) {
		result, ok := Sequencer.SealerResultFor(epoch)
		if !ok {
			return fmt.Errorf("attachAVCConsensusFields: %w: epoch %d, block %d",
				Sequencer.ErrVDFProofNotReady, epoch, block.BlockNumber)
		}
		if result.Err != nil {
			return fmt.Errorf("attachAVCConsensusFields: VDF sealing failed for epoch %d: %w", epoch, result.Err)
		}
		raw, err := result.Proof.MarshalBinary()
		if err != nil {
			return fmt.Errorf("attachAVCConsensusFields: encoding VDF proof for epoch %d: %w", epoch, err)
		}
		block.VdfProof = raw
		block.SeedEpoch = epoch
		// D-39/D-54 — stamp this node's fleet-checked VDF identity
		// (group ‖ modulus ‖ T) so every adopter compares parameters explicitly
		// and a disagreement names the cause. Empty on Stage-1 (no beacon).
		// Per epoch, so it also names the VDF proof rule in force (A-1 cut-over).
		block.VdfParamsDigest = messaging.VDFIdentityForEpoch(epoch)
	}

	// BlockHash is the orchestrator-submitted identity (transactions, plus the
	// coinbase, zkvm address and timestamp from consensus.header_binding_from_height
	// on, Security/header_binding.go) and is
	// NEVER overwritten here. Consensus fields (Slot/Period/PrevAggCert/
	// FeeRecipients/CommitteeSnapshotHash/VdfProof) travel as their own advisory
	// fields on the block, like AccountNonces — they do not mutate BlockHash.
	// Rebinding BlockHash to the consensus-fields hash broke every tx-only
	// validator (Security.CheckZKBlockValidation, messaging.checkBodyBinding, the
	// AVC structural validator) and the vote, which all recompute the tx-only
	// hash. If the six consensus fields must be signature-covered (M2b's goal),
	// that binding belongs in a SEPARATE ConsensusHash field the vote domain signs
	// — not in BlockHash. RecomputeBlockHashWithConsensusFields is retained for
	// that use.
	//
	// ConsensusHash: the SEPARATE consensus-fields digest, set AFTER all six
	// fields + PrevAggCert + CommitteeSnapshotHash + FeeRecipients are populated
	// above. This is the value the committee's v4 vote signs over, giving those
	// fields tamper-evidence without mutating BlockHash. Deterministic: every node
	// recomputes it from the received block (messaging.checkConsensusBinding).
	block.ConsensusHash = Security.RecomputeBlockHashWithConsensusFields(block)
	// The block is now fully assembled as the locked block and ready to propose;
	// only now report the submitted block superseded. (#4)
	if supersededReport != nil {
		supersededReport()
	}
	return nil
}

// adoptLockedBlock makes block the locked block: its content and identity,
// with every field this function or the round that follows sets cleared, so
// nothing from the earlier round (its period, certificate, anchor, fee split,
// VDF proof) is carried into this one.
func adoptLockedBlock(block, locked *config.ZKBlock) {
	// Keep the locked proposal's consensus fields (slot, reveals, parent
	// certificate, fee split, committee anchor, VDF proof): a re-proposal may
	// change only its period, which the caller sets with the consensus hash.
	// Clear only what is not a proposal field.
	next := *locked
	next.ConsensusHash = common.Hash{}
	next.CommitteeCertificate = ""
	next.StateFingerprint = ""
	next.CommitteePi = nil // per period: the caller stamps the new period's pi
	*block = next
}

// lockedProposalFn and lockedRejectionFn are Sequencer.LockedProposal and
// Sequencer.DeferSupersededReport; seams for tests.
var (
	lockedProposalFn  = Sequencer.LockedProposal
	lockedRejectionFn = Sequencer.DeferSupersededReport
)
