package Structs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"runtime"
	"sort"
	"strings"
	"sync"

	"gossipnode/AVC/BuddyNodes/DataLayer"
	BLS_Signer "gossipnode/AVC/BuddyNodes/MessagePassing/BLS_Signer"
	BLS_Verifier "gossipnode/AVC/BuddyNodes/MessagePassing/BLS_Verifier"
	voteaggregation "gossipnode/AVC/VoteModule"
	"gossipnode/config/PubSubMessages"
	"gossipnode/config/settings"
	"gossipnode/internal/sequencerid"
	"gossipnode/metrics"
	"gossipnode/seednode"

	avcvotes "github.com/JupiterMetaLabs/avc/crdt/votes"
	"github.com/JupiterMetaLabs/ion"
)

// voteCRDTV2Enabled is the read-side half of the D-26(a)/D-51 cutover: the
// tally reads only the v2, block-keyed keyspace. Its write-side counterpart
// (Vote.VoteCRDTDualWrite) was a permanently-true flag and has been removed
// along with its file; that rationale now lives beside the v2 write in
// Vote/Trigger.go.
//
// D-26(a)/D-51 cutover (AVC-CONSENSUS-HANDOVER.md, rev 7): permanently true,
// not env-gated, and a const so the dead branch below is provable — the legacy path below (processVotesFromCRDT_legacy)
// has no per-vote signature and keys its CRDT write on an unauthenticated
// payload field; a naive fix at that ingest point was tried and reverted
// (pre-v3base history) because it also rejects legitimate direct-stream-to-pubsub
// vote relay, which is indistinguishable from forgery at that layer. The real
// authentication boundary is HERE, at tally time, via TallyBlock's
// committee-registered-pubkey + BLS-signature check — so this is the one
// flag flip that actually matters, and it ships in the same coordinated
// fleet-wide restart as every other D-26 fix, not as a separate rollout.
// processVotesFromCRDT_legacy is kept, unreachable, only because
// legacy_vote_panic_test.go calls it directly to pin its own
// malformed-input crash fix; do not route production traffic to it again.
const voteCRDTV2Enabled = true

// envOnStructs is retained for any future flag that needs this exact
// duplication pattern; it no longer determines voteCRDTV2Enabled.

func envOnStructs(key string, def bool) bool {
	v, ok := os.LookupEnv(key)
	if !ok {
		return def
	}
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "0", "false", "no", "off":
		return false
	default:
		return true
	}
}

// ErrNoVotesInCRDT is returned by ProcessVotesFromCRDT when no counted vote for
// the target block is present yet. It is a normal, transient state (votes still
// replicating), not a failure by itself — callers that retry match it with
// errors.Is and only treat a FINAL empty result as an error.
var ErrNoVotesInCRDT = errors.New("no votes found in CRDT")

// ProcessVotesFromCRDT extracts votes for one block and returns the
// aggregated decision (1 accept / -1 reject) and per-peer rejection reasons.
// targetBlockHash is required - votes without matching block_hash are skipped.
// The second return value maps peerID -> rejection_reason for peers that voted -1.
//
// D-26(a)/D-51 cutover (AVC-CONSENSUS-HANDOVER.md, rev 7): voteCRDTV2Enabled
// is now permanently true, so this always takes the block-keyed read via
// avcvotes.TallyBlock against listenerNode.VoteCRDTLayer, decided by the
// unweighted voteaggregation.MajorityDecision (Gap 2 — reputation weight
// must never multiply an already-cast vote) and preserving RejectionReason
// per peer from the typed VoteRecord instead of an untyped map (Gap 1).
//
// The legacy peer-keyed read (listenerNode.CRDTLayer, the seed-node-weighted
// voteaggregation.VoteAggregation) is no longer reachable from here — it has
// no per-vote signature, and its CRDT write is keyed on an unauthenticated
// payload field (D-26(a)). processVotesFromCRDT_legacy is kept in this file,
// unreachable in production, only because legacy_vote_panic_test.go still
// calls it directly to pin its malformed-input crash fix.
//
// height is a required parameter because TallyBlock needs it; every call
// site already has it available.
func ProcessVotesFromCRDT(logger_ctx context.Context, listenerNode *PubSubMessages.BuddyNode, targetBlockHash string, height uint64) (int8, map[string]string, *VoteCertificate, *avcvotes.VoteCertificate, error) {
	if listenerNode == nil {
		logger().Error(logger_ctx, "Listener node not initialized", nil,
			ion.String("function", "Structs.ProcessVotesFromCRDT"))
		return 0, nil, nil, nil, errors.New("listener node not initialized")
	}

	if targetBlockHash == "" {
		logger().Error(logger_ctx, "TargetBlockHash is required for vote processing to avoid mixing votes from different blocks", nil,
			ion.String("function", "Structs.ProcessVotesFromCRDT"))
		return 0, nil, nil, nil, errors.New("targetBlockHash is required for vote processing to avoid mixing votes from different blocks")
	}

	if voteCRDTV2Enabled {
		return processVotesFromCRDT_v2(logger_ctx, listenerNode, targetBlockHash, height)
	}
	// Legacy path has no per-vote BLS signature to aggregate (types.Vote/
	// PubSubMessages.Vote carries no signature field), so it never produces a
	// certificate — nil, not an empty one, since "no certificate available"
	// and "certificate with zero signers" are different states.
	result, rejectionReasons, err := processVotesFromCRDT_legacy(logger_ctx, listenerNode, targetBlockHash)
	return result, rejectionReasons, nil, nil, err
}

// processVotesFromCRDT_v2 is the Stage 4 read path: block-keyed CRDT via
// avcvotes.TallyBlock, unweighted majority via MajorityDecision (Gap 2),
// RejectionReason preserved per peer (Gap 1). Only reachable when
// voteCRDTV2Enabled is true — see ProcessVotesFromCRDT's doc comment.
func processVotesFromCRDT_v2(logger_ctx context.Context, listenerNode *PubSubMessages.BuddyNode, targetBlockHash string, height uint64) (int8, map[string]string, *VoteCertificate, *avcvotes.VoteCertificate, error) {
	if listenerNode.VoteCRDTLayer == nil {
		logger().Error(logger_ctx, "Vote CRDT layer not initialized (v2 path)", nil,
			ion.String("function", "Structs.processVotesFromCRDT_v2"))
		return 0, nil, nil, nil, errors.New("vote CRDT layer not initialized")
	}

	tally, authorized, droppedForgeries, err := verifiedBlockTally(logger_ctx, listenerNode, targetBlockHash, height, false)
	if err != nil {
		return 0, nil, nil, nil, err
	}

	// "Count every validator's vote in the buddy tally again" LLD, §4c: one
	// summary log line per tallied block, unconditional (unlike the Error/Warn
	// lines above, which fire only when something is wrong). len(authorized)
	// is |V| — the voter set size this decision was actually authorized
	// against (the uncapped validator pool by default, or the committee when
	// JMDN_VALIDATOR_VOTER_SET=0) — so an operator can see at a glance
	// whether the tally ran against the pool they expect, alongside how much
	// of the raw CRDT ballot TallyBlock and verifyTallySignatures each
	// discarded for this block.
	logger().Info(logger_ctx, "Tallied block vote CRDT (v2 path)",
		ion.Int("authorized_voters", len(authorized)),
		ion.Int("skipped_unauthorized", tally.SkippedUnauthorized),
		ion.Int("dropped_forgeries", droppedForgeries),
		ion.Int("counted_peers", len(tally.AuthorizedVotesByPeer)),
		ion.Uint64("height", height),
		ion.String("target_block_hash", targetBlockHash),
		ion.String("function", "Structs.processVotesFromCRDT_v2"))

	// Equivocation reporting (reputation side-effect) is an A4 concern,
	// explicitly deferred by the user ("later we will think of the A4
	// reputation weighting"). reporter == nil is a valid, documented no-op
	// (avc/crdt/votes/equivocation.go) — verdicts are still computed and
	// faulted peers are still excluded from SingleVotePeers() below; only
	// the reputation write is skipped for now.
	avcvotes.ApplyEquivocationPolicy(tally, targetBlockHash, height, nil)

	single := tally.SingleVotePeers()
	// W2 vote rules (L1): drop validators with YES for another block at the
	// same (height, period) before anything counts or certifies these votes.
	rulesV2 := voteRulesV2Active(height)
	if rulesV2 {
		applyVoteRulesV2(logger_ctx, listenerNode, height, targetBlockHash, single, tally.Signatures)
	}

	// Gap 1: recover RejectionReason per -1 voter from the typed VoteRecord
	// backing that peer's single counted vote. Equivocating peers (2+
	// distinct values) are excluded from `single` already, so they never
	// reach here — an equivocator's "reason" would be ambiguous anyway
	// (which of its conflicting votes would it belong to).
	rejectionReasons := make(map[string]string, len(single))
	for peerID, voteVal := range single {
		if voteVal != -1 {
			continue
		}
		for _, rec := range tally.Signatures[peerID] {
			if rec.Vote == -1 && rec.RejectionReason != "" {
				rejectionReasons[peerID] = rec.RejectionReason
				break
			}
		}
	}

	if len(single) == 0 {
		// Expected and transient on every round: a buddy is asked for its result
		// right after voting, often before the votes have replicated into its CRDT,
		// and the callers retry (handleVoteResultRequest) or only print
		// (printCRDTVotes). Logging this at ERROR fired on rounds that went on to
		// reach consensus. Debug here; the caller decides whether a FINAL empty
		// result is an error (it matches ErrNoVotesInCRDT).
		logger().Debug(logger_ctx, "No authorized single-vote peers in vote CRDT yet (v2 path)",
			ion.String("target_block_hash", targetBlockHash),
			ion.Uint64("height", height),
			ion.Int("dropped_forgeries", droppedForgeries),
			ion.String("function", "Structs.processVotesFromCRDT_v2"))
		return 0, rejectionReasons, nil, nil, ErrNoVotesInCRDT
	}

	// Phase 1.5 (VALIDATOR-SCALE-VOTE-AGGREGATION-LLD.md §12.5): aggregate the
	// YES voters' already-verified signatures into a certificate, carried as
	// additional evidence. Best-effort and non-fatal — a failure here must
	// never fail the vote decision itself, since the sequencer does not act
	// on this yet (deliberately deferred; see the doc's exit list).
	cert, certErr := buildVoteCertificate(tally, single)
	if certErr != nil {
		logger().Error(logger_ctx, "Failed to build vote certificate (v2 path, non-fatal)", certErr,
			ion.String("target_block_hash", targetBlockHash),
			ion.String("function", "Structs.processVotesFromCRDT_v2"))
	}

	// §5 (VALIDATOR-SCALE-VOTE-AGGREGATION-LLD.md): the bitmap-capable,
	// full-validator-scale certificate (§4/§6, avcvotes.BuildVoteCertificate),
	// alongside Phase 1.5's simpler signer-list one above — not a replacement
	// for it. Reuses `authorized`, the same eligible set already resolved for
	// TallyBlock above, as SnapshotOrder's input: today that's the 7-buddy
	// committee, so this exercises the real §0->§4 pipeline end-to-end now,
	// safely, without needing pinning — nothing downstream reads or depends
	// on this value yet. Best-effort and non-fatal, same discipline as the
	// certificate above: a failure here must never fail the vote decision.
	var validatorCert *avcvotes.VoteCertificate
	_, index := avcvotes.SnapshotOrder(authorized)
	if built, validatorCertErr := avcvotes.BuildVoteCertificate(single, tally.Signatures, index); validatorCertErr != nil {
		logger().Error(logger_ctx, "Failed to build validator-scale vote certificate (v2 path, non-fatal)", validatorCertErr,
			ion.String("target_block_hash", targetBlockHash),
			ion.String("function", "Structs.processVotesFromCRDT_v2"))
	} else {
		validatorCert = &built
	}

	// W2 vote rules (L1): 2/3 of the whole pool, not a majority of the votes
	// that arrived; short of 2/3 either way there is no decision and the
	// round fails.
	if rulesV2 {
		n := poolSizeFor(height, authorized)
		decision, yes, no, need := decidePool(single, n)
		label := map[int8]string{poolAccept: "accept", poolReject: "reject", poolNoAnswer: "none"}[decision]
		metrics.VoteDecisionsTotal.WithLabelValues(label).Inc()
		logger().Info(logger_ctx, "Vote decision (2/3 of pool)",
			ion.String("decision", label),
			ion.Int("yes", yes),
			ion.Int("no", no),
			ion.Int("need", need),
			ion.Int("pool", n),
			ion.Uint64("height", height),
			ion.String("target_block_hash", targetBlockHash),
			ion.String("function", "Structs.processVotesFromCRDT_v2"))
		if decision == poolAccept {
			return 1, rejectionReasons, cert, validatorCert, nil
		}
		return -1, rejectionReasons, cert, validatorCert, nil
	}

	// Gap 2: plain majority over authorized, non-equivocating votes — no
	// weight parameter. Reputation/stake weight must never multiply an
	// already-cast validator vote; see MajorityDecision's doc
	// (AVC/VoteModule/vote_validation.go) for why.
	accepted, err := voteaggregation.MajorityDecision(single)
	if err != nil {
		logger().Error(logger_ctx, "MajorityDecision failed (v2 path)", err,
			ion.String("function", "Structs.processVotesFromCRDT_v2"))
		return 0, rejectionReasons, cert, validatorCert, err
	}

	logger().Debug(logger_ctx, "Vote decision (v2 path)",
		ion.Bool("accepted", accepted),
		ion.Int("single_vote_peers", len(single)),
		ion.String("function", "Structs.processVotesFromCRDT_v2"))

	if accepted {
		return 1, rejectionReasons, cert, validatorCert, nil
	}
	return -1, rejectionReasons, cert, validatorCert, nil
}

// verifyTallySignatures is Stage 5 (JMDN-CRDT-VOTE-MIGRATION-LLD.md §7): it
// re-verifies the BLS signature backing every (peer, value) pair TallyBlock
// authenticated, and returns a tally containing only the pairs that
// actually verify, plus how many were dropped.
//
// Every pair is checked, not just single-vote peers: an equivocating peer's
// two conflicting values must BOTH verify before either counts as real
// evidence — otherwise a single forged element under a real committee
// member's peer ID could manufacture a false equivocation charge against
// them once ApplyEquivocationPolicy runs. "Only verify votes you are
// counting" (the LLD's own CPU-DoS caution) still holds: this only ever
// verifies pairs TallyBlock already ADMITTED, bounded by the same
// maxElementsPerPeerPerBlock ingest cap AddVote enforces — never every
// element ever written.
//
// "Admitted" here means "admitted by TallyBlock and that signature
// verified" — TallyBlock's own authorization gate (the voter's claimed
// pubkey matches the committee record) is the only admission path; the
// unsigned normal-validator seam that used to admit a record with neither
// signature nor key was removed in avc (D-38, commit 66c0e6c).
//
// AuthorizedVotesByPeer[peerID][i] and Signatures[peerID][i] are written in
// lockstep by TallyBlock (same append, same loop iteration), so indexing
// both by i is safe by construction, not by convention.
func verifyTallySignatures(tally avcvotes.BlockTally, chainID, height uint64, blockHash, consensusHash string) (verified avcvotes.BlockTally, dropped int) {
	verified = avcvotes.BlockTally{
		AuthorizedVotesByPeer: make(map[string][]int8, len(tally.AuthorizedVotesByPeer)),
		Signatures:            make(map[string][]avcvotes.VoteRecord, len(tally.Signatures)),
		SkippedUnauthorized:   tally.SkippedUnauthorized,
		MalformedVotes:        tally.MalformedVotes,
		MalformedSignatures:   tally.MalformedSignatures,
	}

	// Flatten every (peerID, value, record) pair into an independent task
	// list first. Each pair's outcome depends ONLY on its own inputs to
	// BLS_Verifier.VerifyForBlock (chainID/height/blockHash/vote/pubkey/sig
	// are all copied into the task, nothing is shared with any other pair),
	// so verifying them concurrently changes nothing about WHAT is checked
	// — only the order/timing of when each check runs. The i>=len(recs)
	// mismatch case is not a crypto op, so it is still counted inline here,
	// exactly as before.
	tasks := make([]tallySigTask, 0, len(tally.Signatures))
	for peerID, values := range tally.AuthorizedVotesByPeer {
		recs := tally.Signatures[peerID]
		for i, v := range values {
			if i >= len(recs) {
				// TallyBlock never produces this — Signatures[peerID] is
				// appended in the same iteration as AuthorizedVotesByPeer[peerID]
				// — but a missing record can't be verified either way, so
				// drop it rather than assume it is valid.
				dropped++
				continue
			}
			tasks = append(tasks, tallySigTask{
				peerID: peerID,
				vote:   v,
				rec:    recs[i],
			})
		}
	}

	verifiedOK := verifyTallySigTasksConcurrently(tasks, chainID, height, blockHash, consensusHash)

	// Reduction is single-threaded and runs strictly after every worker has
	// returned (verifyTallySigTasksConcurrently blocks on its WaitGroup) —
	// tally.AuthorizedVotesByPeer / tally.Signatures are never written to
	// from more than one goroutine, and are built here in a fixed order
	// (task list order, not goroutine completion order), so the resulting
	// maps' CONTENT is identical every run for identical input regardless
	// of how the scheduler interleaves the workers.
	for i, task := range tasks {
		if !verifiedOK[i] {
			dropped++
			continue
		}
		verified.AuthorizedVotesByPeer[task.peerID] = append(verified.AuthorizedVotesByPeer[task.peerID], task.vote)
		verified.Signatures[task.peerID] = append(verified.Signatures[task.peerID], task.rec)
	}

	return verified, dropped
}

// tallySigTask is one independently-verifiable (peer, vote, record) pair —
// the unit of work verifyTallySigTasksConcurrently distributes across its
// bounded worker pool.
type tallySigTask struct {
	peerID string
	vote   int8
	rec    avcvotes.VoteRecord
}

// verifyTallySignaturesWorkers bounds the worker pool used by
// verifyTallySigTasksConcurrently. BLS verification (BLS_Verifier.VerifyForBlock)
// is pure CPU-bound work with no I/O to overlap, so GOMAXPROCS is the natural
// default — more workers than cores cannot do more work per wall-clock
// second, only add scheduling overhead. Var (not const) so tests and
// benchmarks can override it to measure different worker counts, per the
// requirement to actually measure rather than assume a speedup.
var verifyTallySignaturesWorkers = runtime.GOMAXPROCS(0)

// verifyTallySigTasksConcurrently verifies every task's BLS signature on a
// bounded worker pool and returns, for each task index, whether it verified.
// The number of workers spawned is min(verifyTallySignaturesWorkers,
// len(tasks)) — never more goroutines than there is work, and zero
// goroutines at all for an empty task list — satisfying "bounded" in both
// directions, not just an upper cap.
//
// Race-safety by construction, not by locking: `tasks` is read-only for the
// whole call (built once, before any goroutine starts) and `results` is
// written by index, with each index owned by exactly ONE task/goroutine —
// no two goroutines ever write the same slice element, so no mutex is
// needed on `results` itself. The only synchronization is the WaitGroup
// gating the caller's read of `results` until every writer has finished,
// which is what makes those non-overlapping writes safe to read afterward
// under the Go memory model. Intended to be verified with `go test -race`.
func verifyTallySigTasksConcurrently(tasks []tallySigTask, chainID, height uint64, blockHash, consensusHash string) []bool {
	results := make([]bool, len(tasks))
	if len(tasks) == 0 {
		return results
	}

	workers := verifyTallySignaturesWorkers
	if workers < 1 {
		workers = 1
	}
	if workers > len(tasks) {
		workers = len(tasks)
	}

	jobs := make(chan int, len(tasks))
	for i := range tasks {
		jobs <- i
	}
	close(jobs)

	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func() {
			defer wg.Done()
			for idx := range jobs {
				task := tasks[idx]
				resp := BLS_Signer.BLSresponse{PeerID: task.peerID, PubKey: task.rec.BLSPubKeyHex, Signature: task.rec.BLSSignature}
				results[idx] = BLS_Verifier.VerifyForBlock(resp, chainID, height, blockHash, consensusHash, task.vote) == nil
			}
		}()
	}
	wg.Wait()

	return results
}

// processVotesFromCRDT_legacy is the pre-Stage-4 read path, byte-identical
// in behavior to ProcessVotesFromCRDT before that stage.
//
// STATICALLY UNREACHABLE from production code since the D-26(a)/D-51 cutover.
// voteCRDTV2Enabled is hardcoded true (see its declaration), so
// ProcessVotesFromCRDT always routes to processVotesFromCRDT_v2. This function
// is retained only because legacy_vote_panic_test.go calls it directly, which
// is what keeps the malformed-element fix below pinned.
//
// The revertibility this comment used to cite is GONE, not merely unexercised:
// JMDN_VOTE_CRDT_V2 no longer exists anywhere in non-test code, so no env
// override restores this path. Rolling back to it means rolling back the
// binary and restarting the fleet. Do not re-introduce a flag branch here to
// "make it revertible again" without reading the cutover's rollout note first
// — half a fleet on each read path is the mixed-fleet hazard described there.
// Do not add Stage 4 concepts (RejectionReason typing, MajorityDecision,
// TallyBlock) here either; this is a frozen record of the old behaviour.
func processVotesFromCRDT_legacy(logger_ctx context.Context, listenerNode *PubSubMessages.BuddyNode, targetBlockHash string) (int8, map[string]string, error) {
	if listenerNode.CRDTLayer == nil {
		logger().Error(logger_ctx, "Listener node or CRDT layer not initialized", nil,
			ion.String("function", "Structs.ProcessVotesFromCRDT"))
		return 0, nil, errors.New("listener node or CRDT layer not initialized")
	}

	logger().Info(logger_ctx, "Processing votes from CRDT for voting",
		ion.String("target_block_hash", targetBlockHash),
		ion.String("function", "Structs.ProcessVotesFromCRDT"))

	// Get all CRDTs to find all keys that might contain votes
	allCRDTs := listenerNode.CRDTLayer.CRDTLayer.GetAllCRDTs()
	logger().Info(logger_ctx, "Found CRDT keys in storage",
		ion.Int("count", len(allCRDTs)),
		ion.String("function", "Structs.ProcessVotesFromCRDT"))

	// Map to store peer_id -> vote value, block hash, and optional rejection reason
	type peerVote struct {
		vote            int8
		blockHash       string
		rejectionReason string
	}
	voteData := make(map[string]peerVote)

	// Iterate through all CRDT keys
	for key := range allCRDTs {
		votes, exists := DataLayer.GetSet(listenerNode.CRDTLayer, key)
		logger().Info(logger_ctx, "Key exists in CRDT",
			ion.String("key", key),
			ion.Bool("exists", exists),
			ion.String("function", "Structs.ProcessVotesFromCRDT"))

		if !exists || len(votes) == 0 {
			continue
		}

		// Parse each vote and extract vote value
		for _, voteStr := range votes {
			var voteDataObj map[string]interface{}
			if err := json.Unmarshal([]byte(voteStr), &voteDataObj); err != nil {
				logger().Error(logger_ctx, "Failed to parse vote", err,
					ion.String("vote_str", voteStr),
					ion.String("function", "Structs.ProcessVotesFromCRDT"))
				continue
			}

			// Check if this is a vote message
			voteValueRaw, isVote := voteDataObj["vote"]
			if !isVote {
				continue
			}

			voteValue, ok := voteValueRaw.(float64)
			if !ok {
				// fmt.Sprintf("%v"), not voteValueRaw.(string): this branch
				// runs precisely BECAUSE the value is not the expected type,
				// so asserting a second concrete type here is unsound. It
				// panicked on JSON null, bool, object and array -- every shape
				// that is neither float64 nor string. The element is
				// peer-supplied via the CRDT, so one node gossiping a
				// malformed vote crashed every legacy-path node that read it,
				// and the legacy path WAS the code default back when
				// JMDN_VOTE_CRDT_V2 defaulted off. Since the D-26(a)/D-51
				// cutover that flag is gone and this path is statically
				// unreachable from production code, so this guard is now
				// retained for the test that pins it (and for any future
				// revert) rather than for a live read path.
				logger().Error(logger_ctx, "Invalid vote value type", nil,
					ion.String("vote_value_raw", fmt.Sprintf("%+q", fmt.Sprintf("%v", voteValueRaw))),
					ion.String("vote_value_go_type", fmt.Sprintf("%T", voteValueRaw)),
					ion.String("function", "Structs.ProcessVotesFromCRDT"))
				continue
			}

			blockHashRaw, hasBlockHash := voteDataObj["block_hash"]
			blockHash, blockHashOK := blockHashRaw.(string)

			// Require matching block hash (targetBlockHash is always required now)
			if !hasBlockHash || !blockHashOK {
				logger().Debug(logger_ctx, "Skipping peer vote without block_hash while targeting",
					ion.String("key", key),
					ion.String("target_block_hash", targetBlockHash),
					ion.String("function", "Structs.ProcessVotesFromCRDT"))
				continue
			}
			if blockHash != targetBlockHash {
				logger().Debug(logger_ctx, "Skipping peer vote for block_hash",
					ion.String("key", key),
					ion.String("block_hash", blockHash),
					ion.String("target_block_hash", targetBlockHash),
					ion.String("function", "Structs.ProcessVotesFromCRDT"))
				continue
			}

			// Extract optional rejection reason (present when vote == -1)
			rejectionReason := ""
			if r, ok := voteDataObj["rejection_reason"].(string); ok {
				rejectionReason = r
			}

			// Use the key (which is the peer ID) to store the latest vote for that block
			voteData[key] = peerVote{
				vote:            int8(voteValue),
				blockHash:       blockHash,
				rejectionReason: rejectionReason,
			}
			logger().Debug(logger_ctx, "Added vote for peer",
				ion.String("key", key),
				ion.Int("vote_value", int(voteValue)),
				ion.String("block_hash", blockHash),
				ion.String("function", "Structs.ProcessVotesFromCRDT"))
		}
	}

	if len(voteData) == 0 {
		logger().Error(logger_ctx, "No votes found in CRDT to process", nil,
			ion.String("function", "Structs.ProcessVotesFromCRDT"))
		return 0, nil, ErrNoVotesInCRDT
	}

	// Get peer weights from seed node
	client, err := seednode.NewClient(settings.Get().Network.SeedNode)
	if err != nil {
		logger().Error(logger_ctx, "Failed to create seed node client", err,
			ion.String("function", "Structs.ProcessVotesFromCRDT"))
		return 0, nil, errors.New("failed to create seed node client: " + err.Error())
	}
	// seednode.Client owns a grpc.ClientConn. This runs once per vote-aggregation
	// round, so without the close the buddy accumulates a connection (and its
	// goroutines and file descriptor) every round. Safe as a defer: this is at
	// function-body scope, past both CRDT loops above.
	defer client.Close()

	weights, err := client.ListWeightsofPeers()
	if err != nil {
		// The seed enforces sequencer-only auth on the peer-list read. A buddy is
		// NOT the sequencer, so it cannot fetch weights — but it still must
		// aggregate and sign, or consensus stalls. Fall back to EQUAL weights (1.0
		// per voting peer) instead of aborting. The authoritative committee
		// membership / 2f+1 check still runs on the sequencer's VerifyCertificate.
		// A follow-up would allow committee members to read the peer list on the
		// seed.
		logger().Warn(logger_ctx, "Peer weights unavailable from seed; falling back to EQUAL weights for aggregation",
			ion.String("error", err.Error()),
			ion.String("function", "Structs.ProcessVotesFromCRDT"))
		weights = nil
	}

	// D-26(b): when the seed denied the weight read, membership must still come
	// from SOMEWHERE authenticated. It used to come from nowhere.
	//
	// THE DEFECT. The equal-weight fallback above set `weight := 1.0; exists :=
	// true` for every key present in the CRDT, and `weights == nil` is the
	// NORMAL case on a buddy (the seed enforces sequencer-only auth on the
	// peer-list read — that is what the warning above is about). So on the
	// default path any peer that could get an element into this node's vote
	// CRDT was counted as a full-weight voter, committee member or not. Note
	// this is distinct from D-26(a)/impersonation, which is about writing under
	// ANOTHER peer's identity (addressed by 64f924e + phase 2); this limb is a
	// non-member voting as ITSELF and is not touched by that work.
	//
	// THE FIX. Fall back to EQUAL WEIGHT, not to EQUAL WEIGHT FOR EVERYONE:
	// admission comes from the same authenticated committee source the v2 path
	// already uses (processVotesFromCRDT_v2 -> authorizedCommittee, wired at
	// main.go:1542 on both JMDN_COMMITTEE_V2 settings). The seed's weight map
	// stays authoritative whenever it IS available, so the working path is
	// byte-identical to before.
	//
	// WHY THE FILTERED (blocklist-applied, capped) SET IS RIGHT HERE. This is
	// an "should I COUNT this signer" decision, not a denominator, so D-36's
	// rule points at eligibleMembers rather than FleetEligibleForEpoch — see
	// the doc on messaging.FleetEligibleForEpoch. A buddy-local divergence here
	// cannot inflate quorum either way: this tally is only this buddy's own
	// conclusion, and the authoritative 2f+1 is the sequencer's
	// VerifyCertificate over seated signatures.
	//
	// FAIL CLOSED, and it cannot strand a healthy node. If the committee source
	// is unavailable this returns an error instead of admitting everyone, which
	// matches processVotesFromCRDT_v2 (Utils.go:209-216) and VerifyCertificate.
	// That is safe rather than merely principled: a node with no eligibility
	// source already cannot reach this function at all — the mandatory
	// certificate check in admitZKBlock (messaging.VerifyCertificate ->
	// authenticatedCommittee) reads the SAME committeeEligibilityFn and fails
	// closed, so such a node drops every block long before it tallies one. See
	// the comment above the wiring at main.go:1877.
	var authorizedForFallback map[string]string
	if weights == nil {
		var acErr error
		authorizedForFallback, acErr = authorizedCommittee()
		if acErr != nil {
			logger().Error(logger_ctx, "Peer weights unavailable AND the authenticated committee could not be resolved — refusing to tally rather than counting every CRDT key as a full-weight voter (D-26b)", acErr,
				ion.String("function", "Structs.ProcessVotesFromCRDT"))
			return 0, nil, errors.New("weights unavailable and authorized committee unresolvable: " + acErr.Error())
		}
		logger().Info(logger_ctx, "Using equal weights restricted to the authenticated committee (D-26b)",
			ion.Int("authorized_members", len(authorizedForFallback)),
			ion.String("function", "Structs.ProcessVotesFromCRDT"))
	}

	// Filter to peers that voted AND are entitled to; collect rejection reasons.
	// Weight source: the seed's map when available, else equal weight 1.0 over
	// the authenticated committee resolved just above (never over all comers).
	filteredWeights := make(map[string]float64)
	filteredVoteData := make(map[string]int8)
	rejectionReasons := make(map[string]string)
	for peerID, vote := range voteData {
		weight := 1.0
		var exists bool
		if weights != nil {
			weight, exists = weights[peerID]
		} else {
			_, exists = authorizedForFallback[peerID]
		}
		if exists {
			filteredVoteData[peerID] = vote.vote
			filteredWeights[peerID] = weight
			if vote.vote == -1 && vote.rejectionReason != "" {
				rejectionReasons[peerID] = vote.rejectionReason
			}
			logger().Debug(logger_ctx, "Peer has weight and vote",
				ion.String("peer_id", peerID),
				ion.Float64("weight", weight),
				ion.Int("vote", int(vote.vote)),
				ion.String("block_hash", vote.blockHash),
				ion.String("function", "Structs.ProcessVotesFromCRDT"))
		} else {
			// Name the ACTUAL reason: with the seed's map present this is "not in
			// weights"; without it, it is "not in the authenticated committee"
			// (D-26b). Reporting the wrong one sends whoever reads this log to the
			// seed to debug a committee-membership problem, or the reverse.
			reason := "not present in the seed weight map"
			if weights == nil {
				reason = "not a member of the authenticated committee (equal-weight fallback)"
			}
			logger().Debug(logger_ctx, "Vote skipped: peer not entitled to vote",
				ion.String("peer_id", peerID),
				ion.String("reason", reason),
				ion.String("function", "Structs.ProcessVotesFromCRDT"))
		}
	}

	if len(filteredVoteData) == 0 {
		logger().Error(logger_ctx, "No votes remain after filtering to entitled voters", nil,
			ion.Int("votes_before_filter", len(voteData)),
			ion.Bool("used_seed_weights", weights != nil),
			ion.String("function", "Structs.ProcessVotesFromCRDT"))
		return 0, nil, errors.New("no votes remain after filtering to entitled voters")
	}

	// Call votemodule.VoteAggregation with filtered maps
	result, err := voteaggregation.VoteAggregation(filteredWeights, filteredVoteData)
	if err != nil {
		logger().Error(logger_ctx, "Failed to aggregate votes", err,
			ion.String("function", "Structs.ProcessVotesFromCRDT"))
		return 0, nil, errors.New("failed to aggregate votes: " + err.Error())
	}

	logger().Debug(logger_ctx, "Vote aggregation result",
		ion.Bool("result", result),
		ion.String("function", "Structs.ProcessVotesFromCRDT"))

	// Convert boolean result to int8
	if result {
		return 1, rejectionReasons, nil
	} else {
		return -1, rejectionReasons, nil
	}
}

// verifiedBlockTally is the counting steps processVotesFromCRDT_v2 and the
// CRDT sync early-exit rule (VerifiedVoteSummary) share, so the vote count and
// the sync window's notion of "every vote is in" can never drift apart:
// authorize against the voter set, tally the block-keyed CRDT, drop every
// vote whose BLS signature does not verify against the local block's
// consensus hash, and rescue genuine votes shadowed by junk records. quiet
// suppresses the log lines (the sync window calls this every 200 ms).
func verifiedBlockTally(logger_ctx context.Context, listenerNode *PubSubMessages.BuddyNode, targetBlockHash string, height uint64, quiet bool) (avcvotes.BlockTally, map[string]string, int, error) {
	if listenerNode == nil || listenerNode.VoteCRDTLayer == nil {
		return avcvotes.BlockTally{}, nil, 0, errors.New("vote CRDT layer not initialized")
	}
	// "Count every validator's vote in the buddy tally again" LLD, C6: the
	// tally authorizes against the VOTER set (every eligible validator,
	// uncapped, by default), not the committee seat set — see
	// authorizedVotersFor's doc comment. authorizedCommitteeFor (still used
	// for committee-RESULT-signing authorization elsewhere) is untouched.
	authorized, err := authorizedVotersFor(height)
	if err != nil {
		if !quiet {
			logger().Error(logger_ctx, "Failed to resolve authorized voters (v2 path)", err,
				ion.String("function", "Structs.processVotesFromCRDT_v2"))
		}
		return avcvotes.BlockTally{}, nil, 0, err
	}

	tally, err := avcvotes.TallyBlock(listenerNode.VoteCRDTLayer, height, targetBlockHash, authorized)
	if err != nil {
		if !quiet {
			logger().Error(logger_ctx, "TallyBlock failed (v2 path)", err,
				ion.String("target_block_hash", targetBlockHash),
				ion.String("function", "Structs.processVotesFromCRDT_v2"))
		}
		return avcvotes.BlockTally{}, nil, 0, err
	}

	// Stage 5 (JMDN-CRDT-VOTE-MIGRATION-LLD.md §7): TallyBlock authenticates
	// (the voter's claimed pubkey matches the committee record) but does not
	// cryptographically verify the BLS signature itself — that division of
	// labor is documented on TallyBlock. Drop every (peer, value) pair whose
	// signature does not actually verify before anything downstream counts
	// it or reports it as an equivocation, so a forged element can never be
	// counted and can never manufacture a false equivocation charge against
	// a real peer.
	// VerifyForBlock requires a non-empty ConsensusHash: a vote that
	// doesn't commit to the consensus fields is not a valid vote. The v2 CRDT
	// path only carries the block-hash string, not the block itself, so the
	// hash is sourced here from this node's own consensus-message cache —
	// the same cache handleVoteResultRequest already trusts for the identical
	// purpose (D-26c). A block this node has never seen cannot be verified
	// against (there is nothing to recompute the hash from), so that case
	// fails closed rather than falling back to an unbound verification.
	cm := PubSubMessages.LookupConsensusMessageByBlockHash(targetBlockHash)
	if cm == nil || cm.ZKBlock == nil {
		if !quiet {
			logger().Error(logger_ctx, "No local block for target hash — cannot verify vote signatures (v2 path)", nil,
				ion.String("target_block_hash", targetBlockHash),
				ion.String("function", "Structs.processVotesFromCRDT_v2"))
		}
		return avcvotes.BlockTally{}, nil, 0, fmt.Errorf("no local block for %s: cannot verify vote signatures", targetBlockHash)
	}
	consensusHash := cm.ZKBlock.ConsensusHashHex()
	verified, droppedForgeries := verifyTallySignatures(tally, BLS_Signer.DomainChainID(), height, targetBlockHash, consensusHash)
	if droppedForgeries > 0 && !quiet {
		logger().Error(logger_ctx, "Dropped votes with invalid BLS signatures (v2 path)", nil,
			ion.Int("dropped", droppedForgeries),
			ion.String("target_block_hash", targetBlockHash),
			ion.String("function", "Structs.processVotesFromCRDT_v2"))
	}
	// A-3: TallyBlock looks at one record per (peer, vote), the first in sorted
	// order, so a merged junk record can hide a genuine one. Recover any pair
	// that some other candidate record still proves.
	if rescued := rescueShadowedVotes(listenerNode.VoteCRDTLayer, &verified, height, targetBlockHash, consensusHash, authorized, ""); rescued > 0 && !quiet {
		logger().Warn(logger_ctx, "Recovered votes hidden behind invalid signature records (v2 path)",
			ion.Int("rescued", rescued),
			ion.String("target_block_hash", targetBlockHash),
			ion.String("function", "Structs.processVotesFromCRDT_v2"))
	}
	return verified, authorized, droppedForgeries, nil
}

// VoteSetSummary is a committee member's view of one block's verified votes,
// exchanged during CRDT sync (consensus.crdt_sync_early_exit): members close
// their sync window early only when every member's summary equals their own,
// so all of them count the same vote set.
type VoteSetSummary struct {
	// Votes is the number of voters with one counted vote (the same set
	// processVotesFromCRDT_v2 counts: verified, authorized, not equivocating).
	Votes int
	// Expected is the number of authorized voters for the height, minus the
	// sequencer (see expectedVoters).
	Expected int
	// Hash is hex(SHA-256) over the sorted "peer:vote" lines of that set.
	Hash string
	// Stable: the decision on exactly this set cannot change, whatever the
	// votes not counted yet are (decisionStable). Local only.
	Stable bool
	// Margin is the E the stability check used (decisionStability). Local
	// only, for the window log.
	Margin int
}

// VerifiedVoteSummary returns this member's VoteSetSummary for a block, from
// exactly the steps the vote count uses (verifiedBlockTally, then the
// equivocation policy and SingleVotePeers). An error (no local block yet, no
// voter set) means the summary is not known yet; the caller retries.
func VerifiedVoteSummary(listenerNode *PubSubMessages.BuddyNode, targetBlockHash string, height uint64) (VoteSetSummary, error) {
	tally, authorized, _, err := verifiedBlockTally(context.Background(), listenerNode, targetBlockHash, height, true)
	if err != nil {
		return VoteSetSummary{}, err
	}
	avcvotes.ApplyEquivocationPolicy(tally, targetBlockHash, height, nil)
	single := tally.SingleVotePeers()
	if voteRulesV2Active(height) {
		// Same exclusion as the count, so the summary hashes the counted set.
		if cm := PubSubMessages.LookupConsensusMessageByBlockHash(targetBlockHash); cm != nil && cm.ZKBlock != nil {
			for _, dv := range crossBlockDoubleVoters(listenerNode, height, cm.ZKBlock.Period, targetBlockHash, single, tally.Signatures) {
				delete(single, dv.peer)
			}
		}
	}
	exp := expectedVoters(authorized, sequencerid.Get())
	s := summarizeVotes(single, exp)
	s.Stable, s.Margin = decisionStability(single, exp, height, authorized)
	return s, nil
}

// expectedVoters is the number of authorized voters that can vote on a block:
// the authorized pool minus the sequencer, which proposes the block and never
// votes on it. Counting it kept "all votes in" (Votes >= Expected) false in
// every CRDT sync window, so early exit waited for crdt_sync_voter_wait. Only
// the early-exit check reads Expected; the count, quorum and summary hash do not.
func expectedVoters(authorized map[string]string, sequencer string) int {
	n := len(authorized)
	if _, ok := authorized[sequencer]; ok && sequencer != "" {
		n--
	}
	return n
}

// summarizeVotes hashes a counted vote set in a fixed order.
func summarizeVotes(single map[string]int8, expected int) VoteSetSummary {
	lines := make([]string, 0, len(single))
	for peerID, v := range single {
		lines = append(lines, fmt.Sprintf("%s:%d", peerID, v))
	}
	sort.Strings(lines)
	h := sha256.New()
	for _, l := range lines {
		h.Write([]byte(l))
		h.Write([]byte{'\n'})
	}
	return VoteSetSummary{Votes: len(single), Expected: expected, Hash: hex.EncodeToString(h.Sum(nil))}
}
