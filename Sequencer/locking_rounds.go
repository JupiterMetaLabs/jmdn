package Sequencer

// Committee locking rule (internal/locking, docs/finality.md §4) on the
// sequencer. From consensus.locking_from_height on, a round at (h, p) is:
//
//  1. PREPARE: the usual vote-result request, with phase "prepare" and, for
//     p > 0, the timeout certificate TC(h, p-1) that justifies the proposal.
//  2. COMMIT: the approvals form a prepare certificate (PQC); every committee
//     member is asked to commit on it. The COMMIT signatures are the block
//     certificate, verified and stored exactly like the old vote results.
//  3. On failure, TIMEOUT: every member of the round's committee is asked to
//     time out of p (carrying TC(h, p-1)). A quorum is TC(h, p); it is stored,
//     and only then does the height move to period p+1.
//
// A proposal at p > 0 must carry TC(h, p-1), and if that certificate carries a
// prepare certificate, the proposal must be that block (same BlockHash):
// members refuse anything else, so Start refuses it first.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	BLS_Signer "gossipnode/AVC/BuddyNodes/MessagePassing/BLS_Signer"
	"gossipnode/DB_OPs"
	"gossipnode/Sequencer/Alerts"
	"gossipnode/Sequencer/helper"
	"gossipnode/config"
	PubSubMessages "gossipnode/config/PubSubMessages"
	"gossipnode/internal/locking"
	"gossipnode/messaging"
	"gossipnode/metrics"

	"github.com/JupiterMetaLabs/ion"
	"github.com/ethereum/go-ethereum/common"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/peer"
)

// lockingTCStore persists the sequencer's timeout certificates, so a restart
// can continue the height from the last one. A variable so tests can replace
// it.
var lockingTCStore locking.Store = DB_OPs.ConsensusLockStore{}

// Prune the sequencer's on-disk locking state (timeout certificates and locked
// bodies) on EVERY committed height, not only the ones this node proposed:
// NoteHeightCommitted is the single commit point reached by the live receive
// path, the proposer's own commit, ThebeSync and startup recovery, so a height
// committed through sync or failover is cleaned up too. Best-effort (the store
// has no delete, only overwrite-with-empty); a transient error is retried on
// the next committed height. (#6)
func init() {
	messaging.RegisterHeightCommittedHook(func(height uint64) {
		if !messaging.LockingActive(height) {
			return
		}
		flushSupersededThrough(height)
		settleLockedReportsThrough(height)
		pruneLockingThrough(height)
	})
}

// pruneWindow bounds how far below a committed height the prune looks when it
// does not know where it stopped (the first commit after start) or when the
// tip jumped further than that: the sequencer keeps state only for heights it
// proposed, which are at or just above its own committed tip.
const pruneWindow = 256

var (
	pruneMu     sync.Mutex
	prunedUpTo  uint64
	prunedKnown bool
)

// pruneLockingThrough drops the locking state of every height from the last
// one pruned up to height, so a commit that skips heights (startup tip
// recovery, sync, a failover) leaves nothing behind. Best-effort: a failed
// height is retried on the next commit.
func pruneLockingThrough(height uint64) {
	pruneMu.Lock()
	defer pruneMu.Unlock()
	from := uint64(0)
	if height > pruneWindow {
		from = height - pruneWindow
	}
	if prunedKnown && prunedUpTo+1 > from {
		from = prunedUpTo + 1
	}
	if prunedKnown && height <= prunedUpTo {
		return
	}
	failed := false
	for h := from; h <= height; h++ {
		if !messaging.LockingActive(h) {
			continue
		}
		if err := PruneLockingState(h); err != nil {
			failed = true
			logger().Warn(context.Background(), "Locking: could not drop a committed height's timeout certificates and locked bodies",
				ion.String("error", err.Error()),
				ion.Uint64("block_number", h),
				ion.String("function", "Sequencer.pruneLockingThrough"))
		}
	}
	if !failed {
		prunedUpTo, prunedKnown = height, true
	}
}

func lockingTCKey(height, period uint64) string {
	return "locktc:" + strconv.FormatUint(height, 10) + ":" + strconv.FormatUint(period, 10)
}

func saveLockingTC(tc *locking.TC) error {
	raw, err := json.Marshal(tc)
	if err != nil {
		return err
	}
	return lockingTCStore.Put(lockingTCKey(tc.Height, tc.Period), raw)
}

func loadLockingTC(height, period uint64) (*locking.TC, error) {
	raw, err := lockingTCStore.Get(lockingTCKey(height, period))
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return nil, nil
	}
	var tc locking.TC
	if err := json.Unmarshal(raw, &tc); err != nil {
		return nil, fmt.Errorf("decode timeout certificate h=%d p=%d: %w", height, period, err)
	}
	return &tc, nil
}

// lockingVerifierFor is messaging.LockingVerifier; a seam for tests.
var lockingVerifierFor = messaging.LockingVerifier

// ErrLockingNoJustification: a proposal at period > 0 without the timeout
// certificate of the period before.
var ErrLockingNoJustification = errors.New("locking: no timeout certificate for the previous period")

// ErrLockingValue: the proposal is not the block the timeout certificate's
// prepare certificate names.
var ErrLockingValue = errors.New("locking: the height is locked on another block")

// lockingJustification returns TC(h, p-1) for a proposal at (h, p) and
// checks the proposal against it: nil at period 0.
func lockingJustification(block *config.ZKBlock) (*locking.TC, error) {
	if block.Period == 0 {
		return nil, nil
	}
	tc, err := loadLockingTC(block.BlockNumber, block.Period-1)
	if err != nil {
		return nil, err
	}
	if tc == nil {
		return nil, fmt.Errorf("%w (h=%d p=%d)", ErrLockingNoJustification, block.BlockNumber, block.Period-1)
	}
	high, err := lockingVerifierFor(block.PrevHash.Bytes()).VerifyTC(tc)
	if err != nil {
		return nil, fmt.Errorf("stored timeout certificate h=%d p=%d: %w", block.BlockNumber, block.Period-1, err)
	}
	if high != nil && !strings.EqualFold(high.BlockHash, block.BlockHash.Hex()) {
		return nil, fmt.Errorf("%w: must re-propose %s at height %d, got %s", ErrLockingValue, high.BlockHash, block.BlockNumber, block.BlockHash.Hex())
	}
	return tc, nil
}

// lockingRequestTimeout bounds one locking request. COMMIT and TIMEOUT answers
// need no tally, so they come back quickly. A var only so tests can shorten it.
var lockingRequestTimeout = 20 * time.Second

// requestLockingPhase sends one phased request to peerID and returns the
// decoded result payload. An answer without the usual envelope is a refusal.
// The reply is read with the shared result reader (its own 45 s timer), as
// before; requestLockingPhaseRead with bounded=true holds the read to ctx.
func (consensus *Consensus) requestLockingPhase(ctx context.Context, peerID peer.ID, payload map[string]interface{}) (map[string]json.RawMessage, error) {
	return consensus.requestLockingPhaseRead(ctx, peerID, payload, false)
}

// requestLockingPhaseRead is requestLockingPhase; with bounded the reply read
// also ends when ctx does (lockingRequestTimeout, or the caller cancelling),
// instead of only on the reader's 45 s timer.
func (consensus *Consensus) requestLockingPhaseRead(ctx context.Context, peerID peer.ID, payload map[string]interface{}, bounded bool) (map[string]json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(ctx, lockingRequestTimeout)
	defer cancel()
	stream, err := consensus.Host.NewStream(ctx, peerID, config.SubmitMessageProtocol)
	if err != nil {
		return nil, fmt.Errorf("open stream: %w", err)
	}
	defer stream.Close()
	_ = stream.SetDeadline(time.Now().Add(lockingRequestTimeout))

	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	msg := PubSubMessages.NewMessageBuilder(nil).
		SetSender(consensus.Host.ID()).
		SetMessage(string(body)).
		SetTimestamp(time.Now().UTC().Unix()).
		SetACK(PubSubMessages.NewACKBuilder().True_ACK_Message(consensus.Host.ID(), config.Type_VoteResult))
	raw, err := json.Marshal(msg)
	if err != nil {
		return nil, err
	}
	if _, err := stream.Write(append(raw, config.Delimiter)); err != nil {
		return nil, fmt.Errorf("write request: %w", err)
	}
	var resp string
	if bounded {
		resp, _ = consensus.readVoteResultResponseOutcomeCtx(ctx, stream, peerID)
	} else {
		resp = consensus.readVoteResultResponse(stream, peerID)
	}
	if resp == "" {
		return nil, errors.New("no answer")
	}
	env := PubSubMessages.NewMessageBuilder(nil).DeferenceMessage(resp)
	if env == nil || env.Message == "" {
		return nil, fmt.Errorf("refused: %s", truncate(resp, 300))
	}
	var out map[string]json.RawMessage
	if err := json.Unmarshal([]byte(env.Message), &out); err != nil {
		return nil, fmt.Errorf("decode answer: %w", err)
	}
	return out, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// lockingFanOut sends payload to every peer at once and returns the answers
// that came back, keyed by the peer asked.
//
// Each request runs in its own goroutine joined by the WaitGroup. A panic in
// one request is recovered and logged (parity with the goroutine
// orchestrator's panic handling) so one bad peer answer cannot take the node
// down or leave wg.Wait() hanging. Period refusal hints are deliberately NOT
// collected from these answers: at a locked height the period advances only on
// a timeout certificate (ProposerPeriods.AdvanceWithTimeoutCertificate, which
// ignores hints by design), so a refusal hint here would be dead data. (#8)
func (consensus *Consensus) lockingFanOut(ctx context.Context, peers []peer.ID, payload map[string]interface{}) map[peer.ID]map[string]json.RawMessage {
	phase, _ := payload["phase"].(string)
	defer func(start time.Time) {
		metrics.LockingPhaseSeconds.WithLabelValues(metrics.LockingPhaseLabel(phase), metrics.LockingRoleSequencer).Observe(time.Since(start).Seconds())
	}(time.Now())
	var (
		mu  sync.Mutex
		wg  sync.WaitGroup
		out = make(map[peer.ID]map[string]json.RawMessage, len(peers))
	)
	for _, pid := range peers {
		wg.Add(1)
		go func(pid peer.ID) {
			defer wg.Done()
			defer func() {
				if r := recover(); r != nil {
					logger().Error(ctx, "Locking request goroutine panicked",
						fmt.Errorf("panic: %v", r),
						ion.String("peer_id", pid.String()),
						ion.String("phase", fmt.Sprint(payload["phase"])),
						ion.String("function", "Consensus.lockingFanOut"))
				}
			}()
			ans, err := consensus.requestLockingPhase(ctx, pid, payload)
			if err != nil {
				logger().Warn(ctx, "Locking request not answered",
					ion.String("peer_id", pid.String()),
					ion.String("phase", fmt.Sprint(payload["phase"])),
					ion.String("error", err.Error()),
					ion.String("function", "Consensus.lockingFanOut"))
				return
			}
			mu.Lock()
			out[pid] = ans
			mu.Unlock()
		}(pid)
	}
	wg.Wait()
	return out
}

// buildPQC assembles a prepare certificate for block from the PREPARE
// approvals collected in the prepare round: one vote per peer that answered
// with a signature.
func buildPQC(block *config.ZKBlock, prepares []BLS_Signer.BLSresponse) *locking.PQC {
	q := &locking.PQC{
		Height:        block.BlockNumber,
		Period:        block.Period,
		BlockHash:     block.BlockHash.Hex(),
		ConsensusHash: block.ConsensusHashHex(),
		Pi:            block.CommitteePi,
	}
	seen := make(map[string]bool, len(prepares))
	for _, r := range prepares {
		pid := strings.TrimSpace(r.PeerID)
		if !r.Agree || r.Signature == "" || pid == "" || seen[pid] {
			continue
		}
		sig, err := hex.DecodeString(strings.TrimPrefix(r.Signature, "0x"))
		if err != nil || len(sig) == 0 {
			continue
		}
		seen[pid] = true
		q.Votes = append(q.Votes, locking.Vote{Signer: pid, Sig: sig})
	}
	return q
}

// keepVerifiable drops votes that do not verify, so one bad answer cannot
// spoil a certificate the others make. VerifyPQC/VerifyTC fail closed on any
// bad entry by design.
func keepVerifiablePrepares(v locking.Verifier, q *locking.PQC) {
	c, err := v.Committee(q.Height, q.Period)
	if err != nil {
		return
	}
	msg := locking.PrepareMessage(v.ChainID, q.Height, q.Period, q.BlockHash, q.ConsensusHash)
	kept := q.Votes[:0]
	for _, vt := range q.Votes {
		if pub, ok := c.Members[vt.Signer]; ok && v.Verify(pub, msg, vt.Sig) == nil {
			kept = append(kept, vt)
		}
	}
	q.Votes = kept
}

// lockingRoundPeers is the committee of the current round, without this node.
func (consensus *Consensus) lockingRoundPeers() []peer.ID {
	listenerNode := PubSubMessages.NewGlobalVariables().Get_ForListner()
	return committeePeerIDsForRound(consensus.ZKBlockData, listenerNode, consensus.Host.ID())
}

// lockingCommitRound turns the prepare round's approvals into a prepare
// certificate and collects COMMITs on it. Returns the COMMIT responses (the
// block certificate when they reach quorum), or nil when no prepare
// certificate formed.
func (consensus *Consensus) lockingCommitRound(ctx context.Context, prepares []BLS_Signer.BLSresponse) []BLS_Signer.BLSresponse {
	block := consensus.ZKBlockData.GetZKBlock()
	v := lockingVerifierFor(block.PrevHash.Bytes())
	pqc := buildPQC(block, prepares)
	keepVerifiablePrepares(v, pqc)
	if err := v.VerifyPQC(pqc); err != nil {
		consensus.setFailReason(metrics.ReasonNoPrepareCertificate)
		consensus.setRejectSummary("no prepare certificate", err.Error())
		logger().Warn(ctx, "Locking: no prepare certificate for this round",
			ion.Uint64("block_number", block.BlockNumber),
			ion.Uint64("period", block.Period),
			ion.Int("prepares", len(pqc.Votes)),
			ion.String("error", err.Error()),
			ion.String("function", "Consensus.lockingCommitRound"))
		return nil
	}
	// Members may lock on this block now. Keep its body, so a failed round
	// can be followed by proposing it again (LockedProposal).
	if err := saveLockedBlock(block); err != nil {
		logger().Error(ctx, "Locking: could not store the body of a block with a prepare certificate; not committing it",
			err, ion.Uint64("block_number", block.BlockNumber),
			ion.String("function", "Consensus.lockingCommitRound"))
		return nil
	}
	payload := map[string]interface{}{
		"phase":          "commit",
		"block_hash":     block.BlockHash.Hex(),
		"block_number":   block.BlockNumber,
		"consensus_hash": block.ConsensusHashHex(),
		"pqc":            pqc,
	}
	start := time.Now()
	var commits []BLS_Signer.BLSresponse
	var cutShort []peer.ID
	grace := lockingCommitGrace()
	if grace > 0 {
		// Stop once the COMMITs certify, plus grace (consensus.locking_commit_grace).
		commits, cutShort = consensus.collectCommitsUntilCertified(ctx, consensus.lockingRoundPeers(), payload, grace)
	} else {
		// Today: wait for every member's answer.
		for pid, ans := range consensus.lockingFanOut(ctx, consensus.lockingRoundPeers(), payload) {
			if r := commitFromAnswer(pid, ans); r != nil {
				commits = append(commits, *r)
			}
		}
	}
	logger().Info(ctx, "Locking: commit round finished",
		ion.Uint64("block_number", block.BlockNumber),
		ion.Uint64("period", block.Period),
		ion.Int("prepares", len(pqc.Votes)),
		ion.Int("commits", len(commits)),
		ion.Bool("stopped_at_quorum", len(cutShort) > 0),
		ion.Int("cut_short", len(cutShort)),
		ion.Int64("elapsed_ms", time.Since(start).Milliseconds()),
		ion.Int64("grace_ms", grace.Milliseconds()),
		ion.String("function", "Consensus.lockingCommitRound"))
	return commits
}

// lockingTimeoutRound asks the round's committee to time out of the current
// (h, p) and, on a quorum, stores TC(h, p).
func (consensus *Consensus) lockingTimeoutRound(ctx context.Context, block *config.ZKBlock, peers []peer.ID) (*locking.TC, error) {
	h, p := block.BlockNumber, block.Period
	payload := map[string]interface{}{
		"phase":        "timeout",
		"block_number": h,
		"period":       p,
	}
	if p > 0 {
		prev, err := loadLockingTC(h, p-1)
		if err != nil {
			return nil, err
		}
		if prev == nil {
			return nil, fmt.Errorf("%w (h=%d p=%d)", ErrLockingNoJustification, h, p-1)
		}
		payload["tc"] = prev
	}
	answers := consensus.lockingFanOut(ctx, peers, payload)
	tc := &locking.TC{Height: h, Period: p}
	if messaging.SeedV2Active(h) {
		// W2: the committee this TC is verified against is drawn from pi(h, p).
		pi, err := messaging.SignCommitteePi(h, p)
		if err != nil {
			return nil, err
		}
		tc.Pi = pi
	}
	for pid, ans := range answers {
		var to locking.Timeout
		if err := json.Unmarshal(ans["timeout"], &to); err != nil {
			continue
		}
		if to.Signer != pid.String() || to.Height != h || to.Period != p {
			continue
		}
		tc.Timeouts = append(tc.Timeouts, to)
	}
	v := lockingVerifierFor(block.PrevHash.Bytes())
	keepVerifiableTimeouts(v, tc)
	keepConsistentTimeouts(tc)
	if _, err := v.VerifyTC(tc); err != nil {
		return nil, err
	}
	if err := saveLockingTC(tc); err != nil {
		return nil, fmt.Errorf("store timeout certificate: %w", err)
	}
	return tc, nil
}

// keepVerifiableTimeouts drops timeouts that do not verify on their own,
// including one carrying a prepare certificate that does not verify, so one
// faulty member cannot stop the others' certificate from forming.
func keepVerifiableTimeouts(v locking.Verifier, tc *locking.TC) {
	kept := tc.Timeouts[:0]
	for _, to := range tc.Timeouts {
		if v.VerifyTimeout(tc.Height, tc.Period, to) == nil {
			kept = append(kept, to)
		}
	}
	tc.Timeouts = kept
}

// keepConsistentTimeouts drops a timeout whose prepare certificate names a
// different block than one already kept at the same period, so one
// inconsistent entry cannot stop the certificate from forming.
func keepConsistentTimeouts(tc *locking.TC) {
	seen := map[uint64]string{}
	kept := tc.Timeouts[:0]
	for _, to := range tc.Timeouts {
		if hq := to.HighPQC; hq != nil {
			if id, ok := seen[hq.Period]; ok && id != hq.BlockID() {
				continue
			}
			seen[hq.Period] = hq.BlockID()
		}
		kept = append(kept, to)
	}
	tc.Timeouts = kept
}

// lockingAdvanceLater captures what the timeout round of a failed round at a
// locked height needs, under the consensus lock, and returns the round itself
// to run after the lock is released: it makes network calls.
func (consensus *Consensus) lockingAdvanceLater(ctx context.Context, height uint64, reason string) func() {
	blk := *consensus.ZKBlockData.GetZKBlock()
	peers := consensus.lockingRoundPeers()
	return func() { consensus.lockingAdvance(ctx, &blk, peers, height, reason) }
}

// lockingAdvance runs the timeout round after a failed round at a locked
// height and moves the height to the next period only with its timeout
// certificate. Without one the period stays: the next attempt at it fails at
// the members who timed out, and the timeout round runs again.
func (consensus *Consensus) lockingAdvance(ctx context.Context, block *config.ZKBlock, peers []peer.ID, height uint64, reason string) {
	tc, err := consensus.lockingTimeoutRound(ctx, block, peers)
	if err != nil {
		logger().Error(ctx, "Locking: no timeout certificate; the height stays at its period",
			err,
			ion.Uint64("block_number", height),
			ion.String("reason", reason),
			ion.String("function", "Consensus.lockingAdvance"))
		// Keep asking for the timeouts, so the period moves as soon as enough
		// members are back, before the next proposal at this height. A new
		// block at the same period would be refused by every member that
		// already signed this period's block (one block per round).
		consensus.retryTimeoutLater(block, peers, reason)
		return
	}
	if !messaging.DefaultProposerPeriods.AdvanceWithTimeoutCertificate(height, tc.Period+1) {
		if messaging.DefaultProposerPeriods.PeriodFor(height) > tc.Period {
			// Already past this period (a proposal at the height resumed from
			// the stored certificate first): nothing is stuck.
			return
		}
		// The height cannot advance past its cap: it can no longer commit and
		// would stall silently. Match the non-locked rejected-block path and
		// page an operator rather than only logging. (#3)
		logger().Error(ctx, "Locking: timeout certificate formed but the period did not move (cap or already ahead); height can no longer commit",
			fmt.Errorf("locked height %d stalled at period cap (tc_period %d)", height, tc.Period),
			ion.Uint64("block_number", height),
			ion.Uint64("tc_period", tc.Period),
			ion.String("reason", reason),
			ion.String("function", "Consensus.lockingAdvance"))
		Alerts.NewAlertBuilder(ctx).
			AlertName(helper.Alert_Consensus_LockedHeightStalled).
			Status(Alerts.AlertStatusError).
			Severity(Alerts.SeverityError).
			Description("Locked height stalled — period cap reached, block can no longer commit").
			Label("block_number", strconv.FormatUint(height, 10)).
			Label("tc_period", strconv.FormatUint(tc.Period, 10)).
			Label("reason", reason).
			Send()
		return
	}
	logger().Info(ctx, "Locking: timeout certificate formed; next proposal at the next period",
		ion.Uint64("block_number", height),
		ion.Uint64("next_period", tc.Period+1),
		ion.Int("timeouts", len(tc.Timeouts)),
		ion.String("reason", reason),
		ion.String("function", "Consensus.lockingAdvance"))
}

// Timeout-round retries after a failed timeout round (see retryTimeoutLater).
var (
	timeoutRetryEvery    = 10 * time.Second
	timeoutRetryAttempts = 60
	timeoutRetryMu       sync.Mutex
	timeoutRetries       = map[uint64]*timeoutRetry{}
)

// timeoutRetry is one height's pending timeout round: the failed round's
// block, at the period that did not get its timeout certificate.
type timeoutRetry struct {
	mu        sync.Mutex
	consensus *Consensus
	block     config.ZKBlock
	peers     []peer.ID
	reason    string
}

// run asks the round's committee for its timeouts once. True when the height
// has moved past the period (now, or already by another path).
func (r *timeoutRetry) run(ctx context.Context) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	height, period := r.block.BlockNumber, r.block.Period
	if messaging.DefaultProposerPeriods.PeriodFor(height) > period {
		return true
	}
	tc, err := r.consensus.lockingTimeoutRound(ctx, &r.block, timeoutRetryPeers(&r.block, r.peers, r.consensus.Host.ID()))
	if err != nil {
		logger().Warn(ctx, "Locking: timeout round retry: still no timeout certificate",
			ion.Uint64("block_number", height),
			ion.Uint64("period", period),
			ion.String("error", err.Error()),
			ion.String("function", "timeoutRetry.run"))
		return false
	}
	if messaging.DefaultProposerPeriods.AdvanceWithTimeoutCertificate(height, tc.Period+1) {
		logger().Info(ctx, "Locking: timeout certificate formed on retry; next proposal at the next period",
			ion.Uint64("block_number", height),
			ion.Uint64("next_period", tc.Period+1),
			ion.Int("timeouts", len(tc.Timeouts)),
			ion.String("reason", r.reason),
			ion.String("function", "timeoutRetry.run"))
		return true
	}
	return messaging.DefaultProposerPeriods.PeriodFor(height) > period
}

// timeoutRetryPeers is the whole seated committee of block's round, without
// this node, so members that were unreachable in the failed round are asked
// again. Falls back to the failed round's peers.
func timeoutRetryPeers(block *config.ZKBlock, fallback []peer.ID, self peer.ID) []peer.ID {
	seated, err := messaging.SelectCommittee(messaging.RoundContextForBlock(block))
	if err != nil || len(seated) == 0 {
		return fallback
	}
	out := make([]peer.ID, 0, len(seated))
	for _, m := range seated {
		id, err := peer.Decode(m.PeerID)
		if err != nil || id == self {
			continue
		}
		out = append(out, id)
	}
	if len(out) == 0 {
		return fallback
	}
	return out
}

// retryTimeoutLater keeps the failed timeout round of block's height pending
// and retries it in the background every timeoutRetryEvery, until its
// certificate forms, the next proposal at the height takes it over
// (RetryPendingTimeout), or timeoutRetryAttempts run out.
func (consensus *Consensus) retryTimeoutLater(block *config.ZKBlock, peers []peer.ID, reason string) {
	if block == nil {
		return
	}
	r := &timeoutRetry{consensus: consensus, block: *block, peers: peers, reason: reason}
	height := block.BlockNumber
	timeoutRetryMu.Lock()
	timeoutRetries[height] = r
	timeoutRetryMu.Unlock()
	go func() {
		for i := 0; i < timeoutRetryAttempts; i++ {
			time.Sleep(timeoutRetryEvery)
			timeoutRetryMu.Lock()
			current := timeoutRetries[height] == r
			timeoutRetryMu.Unlock()
			if !current {
				return
			}
			if r.run(context.Background()) {
				timeoutRetryMu.Lock()
				if timeoutRetries[height] == r {
					delete(timeoutRetries, height)
				}
				timeoutRetryMu.Unlock()
				return
			}
		}
	}()
}

// RetryPendingTimeout runs height's pending timeout round once, before a new
// proposal at the height is stamped, and drops it: the proposal then goes out
// at the next period when the certificate forms. A no-op when nothing is
// pending.
func RetryPendingTimeout(height uint64) {
	timeoutRetryMu.Lock()
	r := timeoutRetries[height]
	delete(timeoutRetries, height)
	timeoutRetryMu.Unlock()
	if r != nil {
		r.run(context.Background())
	}
}

// ResumeLockingPeriod moves a locked height's period past every timeout
// certificate this sequencer stored, after a restart. Bounded by the period
// cap.
func ResumeLockingPeriod(height uint64) {
	p := messaging.DefaultProposerPeriods.PeriodFor(height)
	for p < config.MaxPeriodAt(height) {
		tc, err := loadLockingTC(height, p)
		if err != nil || tc == nil {
			return
		}
		if !messaging.DefaultProposerPeriods.AdvanceWithTimeoutCertificate(height, p+1) {
			return
		}
		p++
	}
}

// lockedBlockMayCommit reports whether block gathered a prepare certificate
// at a locked height: members may have locked on it, and then a later period
// can only certify it again. Whether they did is known only when the height
// commits, so a failed round's report for such a block is held until then
// (deferLockedReport) instead of being sent or dropped.
func lockedBlockMayCommit(block *config.ZKBlock) bool {
	if block == nil || !messaging.LockingActive(block.BlockNumber) {
		return false
	}
	b, err := loadLockedBlock(block.BlockNumber, block.BlockHash.Hex())
	return err == nil && b != nil
}

// pendingReport is a not-landed report held until its height commits.
type pendingReport struct {
	block          *config.ZKBlock
	reason, detail string
}

// storedReport is a pendingReport as kept in the lock store, so a restart
// before the height commits does not lose it. Only what the report needs is
// kept: the block's number, hash and transactions.
type storedReport struct {
	BlockNumber  uint64               `json:"block_number"`
	BlockHash    common.Hash          `json:"block_hash"`
	Transactions []config.Transaction `json:"transactions"`
	Reason       string               `json:"reason"`
	Detail       string               `json:"detail"`
}

const (
	reportKindSuperseded = "superseded"
	reportKindLocked     = "locked"
	reportIndexKey       = "lockrepidx"
)

func reportKey(kind string, height uint64) string {
	return "lockrep:" + kind + ":" + strconv.FormatUint(height, 10)
}

var reportsLoaded bool

// loadReportsLocked reads the reports kept before a restart into the maps,
// once. Caller holds reportsMu.
func loadReportsLocked() {
	if reportsLoaded {
		return
	}
	reportsLoaded = true
	raw, err := lockingTCStore.Get(reportIndexKey)
	if err != nil || len(raw) == 0 {
		return
	}
	var heights []uint64
	if json.Unmarshal(raw, &heights) != nil {
		return
	}
	for _, h := range heights {
		for kind, m := range map[string]map[uint64][]pendingReport{reportKindSuperseded: supersededReports, reportKindLocked: lockedReports} {
			raw, err := lockingTCStore.Get(reportKey(kind, h))
			if err != nil || len(raw) == 0 {
				continue
			}
			var stored []storedReport
			if json.Unmarshal(raw, &stored) != nil {
				continue
			}
			for _, r := range stored {
				b := &config.ZKBlock{BlockNumber: r.BlockNumber, BlockHash: r.BlockHash, Transactions: r.Transactions}
				addPending(m, pendingReport{block: b, reason: r.Reason, detail: r.Detail})
			}
		}
	}
}

// persistReportsLocked writes the reports held at heights (both kinds) and
// the index. Best-effort: a failed write leaves only the in-memory copy.
// Caller holds reportsMu.
func persistReportsLocked(heights ...uint64) {
	for _, h := range heights {
		for kind, m := range map[string]map[uint64][]pendingReport{reportKindSuperseded: supersededReports, reportKindLocked: lockedReports} {
			var raw []byte
			if rs := m[h]; len(rs) > 0 {
				stored := make([]storedReport, 0, len(rs))
				for _, r := range rs {
					stored = append(stored, storedReport{BlockNumber: r.block.BlockNumber, BlockHash: r.block.BlockHash, Transactions: r.block.Transactions, Reason: r.reason, Detail: r.detail})
				}
				raw, _ = json.Marshal(stored)
			}
			if err := lockingTCStore.Put(reportKey(kind, h), raw); err != nil {
				logger().Warn(context.Background(), "Locking: could not keep a pending not-landed report on disk",
					ion.String("error", err.Error()), ion.Uint64("block_number", h),
					ion.String("function", "Sequencer.persistReportsLocked"))
			}
		}
	}
	set := map[uint64]bool{}
	for h := range supersededReports {
		set[h] = true
	}
	for h := range lockedReports {
		set[h] = true
	}
	idx := make([]uint64, 0, len(set))
	for h := range set {
		idx = append(idx, h)
	}
	var raw []byte
	if len(idx) > 0 {
		raw, _ = json.Marshal(idx)
	}
	_ = lockingTCStore.Put(reportIndexKey, raw)
}

// heightsOf lists the heights of rs.
func heightsOf(rs []pendingReport) []uint64 {
	seen := map[uint64]bool{}
	var out []uint64
	for _, r := range rs {
		if !seen[r.block.BlockNumber] {
			seen[r.block.BlockNumber] = true
			out = append(out, r.block.BlockNumber)
		}
	}
	return out
}

var (
	reportsMu sync.Mutex
	// supersededReports: submitted blocks replaced by the height's locked
	// block, reported when the round ends (flushSupersededReports). The
	// orchestrator writes INCLUDED when the submit call returns; a report that
	// arrived first would be overwritten by it.
	supersededReports = map[uint64][]pendingReport{}
	// lockedReports: failed-round reports for blocks with a prepare
	// certificate, settled when the height commits (settleLockedReportsThrough).
	lockedReports = map[uint64][]pendingReport{}
)

// supersededReason is the reason reported for a submitted block replaced by
// the height's locked block.
const supersededReason = "superseded: the height is locked on another block, proposed again instead"

// addPending records r under its height, once per block hash.
func addPending(m map[uint64][]pendingReport, r pendingReport) {
	h := r.block.BlockNumber
	for _, p := range m[h] {
		if p.block.BlockHash == r.block.BlockHash {
			return
		}
	}
	m[h] = append(m[h], r)
}

// takePendingThrough removes and returns every entry at or below height.
func takePendingThrough(m map[uint64][]pendingReport, height uint64) []pendingReport {
	var out []pendingReport
	for h, rs := range m {
		if h <= height {
			out = append(out, rs...)
			delete(m, h)
		}
	}
	return out
}

// DeferSupersededReport records that the submitted block was replaced by the
// locked block lockedHash at its height. Reported when the round ends.
func DeferSupersededReport(submitted *config.ZKBlock, lockedHash string) {
	if submitted == nil {
		return
	}
	cp := *submitted
	reportsMu.Lock()
	loadReportsLocked()
	addPending(supersededReports, pendingReport{block: &cp, reason: supersededReason, detail: "locked on " + lockedHash})
	persistReportsLocked(cp.BlockNumber)
	reportsMu.Unlock()
}

// flushSupersededReports reports every submitted block recorded at height as
// not landed.
func flushSupersededReports(height uint64) {
	reportsMu.Lock()
	loadReportsLocked()
	pending := supersededReports[height]
	delete(supersededReports, height)
	if len(pending) > 0 {
		persistReportsLocked(height)
	}
	reportsMu.Unlock()
	for _, p := range pending {
		sendRejectionReport(p.block, p.reason, p.detail)
	}
}

// flushSupersededThrough reports every submitted block recorded at or below
// height (a commit can skip heights this node recorded).
func flushSupersededThrough(height uint64) {
	reportsMu.Lock()
	loadReportsLocked()
	pending := takePendingThrough(supersededReports, height)
	if len(pending) > 0 {
		persistReportsLocked(heightsOf(pending)...)
	}
	reportsMu.Unlock()
	for _, p := range pending {
		sendRejectionReport(p.block, p.reason, p.detail)
	}
}

// deferLockedReport holds a failed round's report for a block with a prepare
// certificate until its height commits.
func deferLockedReport(block *config.ZKBlock, reason, detail string) {
	if block == nil {
		return
	}
	cp := *block
	reportsMu.Lock()
	loadReportsLocked()
	addPending(lockedReports, pendingReport{block: &cp, reason: reason, detail: detail})
	persistReportsLocked(cp.BlockNumber)
	reportsMu.Unlock()
}

// committedBlockHash reads the block committed at height; a seam for tests.
var committedBlockHash = func(height uint64) (common.Hash, error) {
	b, err := DB_OPs.GetZKBlockByNumber(nil, height)
	if err != nil {
		return common.Hash{}, err
	}
	if b == nil {
		return common.Hash{}, fmt.Errorf("block %d not stored", height)
	}
	return b.BlockHash, nil
}

// settleLockedReportsThrough settles held reports at or below height: a block
// that is not the one committed at its height did not land, so it is reported
// now; the committed one is dropped. If the committed block cannot be read the
// report is sent with the read error, so a block that did not land is never
// left marked included.
func settleLockedReportsThrough(height uint64) {
	reportsMu.Lock()
	loadReportsLocked()
	pending := takePendingThrough(lockedReports, height)
	if len(pending) > 0 {
		persistReportsLocked(heightsOf(pending)...)
	}
	reportsMu.Unlock()
	for _, p := range pending {
		got, err := committedBlockHash(p.block.BlockNumber)
		if err == nil && got == p.block.BlockHash {
			continue
		}
		detail := p.detail
		if err == nil {
			detail = strings.TrimSpace(detail + " (height committed " + got.Hex() + ")")
		} else {
			detail = strings.TrimSpace(detail + " (committed block unreadable: " + err.Error() + ")")
		}
		sendRejectionReport(p.block, p.reason, detail)
	}
}

func lockedBlockKey(height uint64, blockHash string) string {
	return "lockblk:" + strconv.FormatUint(height, 10) + ":" + strings.ToLower(strings.TrimSpace(blockHash))
}

// saveLockedBlock keeps the body of a block that gathered a prepare
// certificate: members may lock on it, and if the round then fails the height
// can only be certified by proposing exactly this block again.
func saveLockedBlock(b *config.ZKBlock) error {
	raw, err := json.Marshal(b)
	if err != nil {
		return err
	}
	if err := indexLockedBlock(b.BlockNumber, b.BlockHash.Hex()); err != nil {
		return err
	}
	return lockingTCStore.Put(lockedBlockKey(b.BlockNumber, b.BlockHash.Hex()), raw)
}

func lockedBlockIndexKey(height uint64) string {
	return "lockblkidx:" + strconv.FormatUint(height, 10)
}

// indexLockedBlock records blockHash among the locked bodies kept at height,
// so PruneLockingState can find them. Written before the body, so a body on
// disk is always indexed.
func indexLockedBlock(height uint64, blockHash string) error {
	hashes, err := lockedBlockIndex(height)
	if err != nil {
		return err
	}
	key := strings.ToLower(strings.TrimSpace(blockHash))
	for _, h := range hashes {
		if h == key {
			return nil
		}
	}
	raw, err := json.Marshal(append(hashes, key))
	if err != nil {
		return err
	}
	return lockingTCStore.Put(lockedBlockIndexKey(height), raw)
}

func lockedBlockIndex(height uint64) ([]string, error) {
	raw, err := lockingTCStore.Get(lockedBlockIndexKey(height))
	if err != nil || len(raw) == 0 {
		return nil, err
	}
	var hashes []string
	if err := json.Unmarshal(raw, &hashes); err != nil {
		return nil, fmt.Errorf("decode locked block index at %d: %w", height, err)
	}
	return hashes, nil
}

// PruneLockingState drops the timeout certificates and locked block bodies
// kept for height, once a block at that height is committed: nothing at a
// committed height is proposed again. The store has no delete, so each entry
// is overwritten with an empty value, which reads back as absent.
func PruneLockingState(height uint64) error {
	var errs []error
	for p := uint64(0); p <= config.MaxPeriodAt(height); p++ {
		raw, err := lockingTCStore.Get(lockingTCKey(height, p))
		if err != nil {
			errs = append(errs, err)
			break
		}
		if len(raw) == 0 {
			// TCs are formed in period order, so the first gap ends them.
			break
		}
		if err := lockingTCStore.Put(lockingTCKey(height, p), nil); err != nil {
			errs = append(errs, err)
		}
	}
	hashes, err := lockedBlockIndex(height)
	if err != nil {
		errs = append(errs, err)
	}
	for _, h := range hashes {
		if err := lockingTCStore.Put(lockedBlockKey(height, h), nil); err != nil {
			errs = append(errs, err)
		}
	}
	if len(hashes) > 0 && len(errs) == 0 {
		if err := lockingTCStore.Put(lockedBlockIndexKey(height), nil); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func loadLockedBlock(height uint64, blockHash string) (*config.ZKBlock, error) {
	raw, err := lockingTCStore.Get(lockedBlockKey(height, blockHash))
	if err != nil || len(raw) == 0 {
		return nil, err
	}
	var b config.ZKBlock
	if err := json.Unmarshal(raw, &b); err != nil {
		return nil, fmt.Errorf("decode locked block %s at %d: %w", blockHash, height, err)
	}
	return &b, nil
}

// LockedProposal returns the block the next proposal at height must be, when
// the latest timeout certificate names one (nil: any block). prevHash is the
// parent of the height. It errors when the height is locked on a block whose
// body this sequencer does not hold.
func LockedProposal(height uint64, prevHash []byte) (*config.ZKBlock, error) {
	RetryPendingTimeout(height)
	ResumeLockingPeriod(height)
	p := messaging.DefaultProposerPeriods.PeriodFor(height)
	if p == 0 {
		return nil, nil
	}
	tc, err := loadLockingTC(height, p-1)
	if err != nil || tc == nil {
		return nil, err
	}
	high, err := lockingVerifierFor(prevHash).VerifyTC(tc)
	if err != nil {
		return nil, fmt.Errorf("stored timeout certificate h=%d p=%d: %w", height, p-1, err)
	}
	if high == nil {
		return nil, nil
	}
	b, err := loadLockedBlock(height, high.BlockHash)
	if err != nil {
		return nil, err
	}
	if b == nil {
		// This sequencer did not run the prepare round (the role moved, or its
		// store was lost). The members who prepared the block hold it: fetch it
		// from them, check it against the certificate, and keep it.
		b, err = fetchLockedBody(height, prevHash, high)
		if err != nil {
			return nil, fmt.Errorf("%w: height %d is locked on %s, whose body this sequencer does not hold: %v", ErrLockingValue, height, high.BlockHash, err)
		}
	}
	return b, nil
}

// lockingHost is the libp2p host used to fetch a locked block's body from
// committee members (SetLockingHost). Nil: no fetch.
var lockingHost host.Host

// SetLockingHost wires the host LockedProposal uses to fetch a locked block's
// body it does not hold. Call once at startup.
func SetLockingHost(h host.Host) { lockingHost = h }

// lockingBodyRequest asks one peer for its copy of blockHash; a seam for tests.
var lockingBodyRequest = func(ctx context.Context, pid peer.ID, height uint64, blockHash string) (*config.ZKBlock, error) {
	if lockingHost == nil {
		return nil, errors.New("no host wired")
	}
	c := &Consensus{Host: lockingHost}
	ans, err := c.requestLockingPhase(ctx, pid, map[string]interface{}{
		"phase":        "body",
		"block_hash":   blockHash,
		"block_number": height,
	})
	if err != nil {
		return nil, err
	}
	var b config.ZKBlock
	if err := json.Unmarshal(ans["block"], &b); err != nil {
		return nil, fmt.Errorf("decode block: %w", err)
	}
	return &b, nil
}

// lockingBodyCheck is messaging.VerifyLockedBody; a seam for tests.
var lockingBodyCheck = messaging.VerifyLockedBody

// lockingBodyFetchTimeout bounds the whole fetch, all signers together: it
// runs on the block submission path.
var lockingBodyFetchTimeout = 10 * time.Second

// ClearRoundFields clears every field a proposal round sets (period, slot,
// reveals, parent certificate, fee split, committee anchor, VDF proof,
// consensus hash, certificate, state fingerprint), leaving the block's own
// content: transactions, header and body. Two copies of one proposal agree on
// what is left whatever happened to them after the round.
func ClearRoundFields(b *config.ZKBlock) {
	b.Slot = 0
	b.Period = 0
	b.RandaoReveals = nil
	b.PrevAggCert = nil
	b.FeeRecipients = nil
	b.CommitteeSnapshotHash = nil
	b.CommitteeSnapshotAnchor = ""
	b.CommitteePi = nil
	b.VdfProof = nil
	b.SeedEpoch = 0
	b.VdfParamsDigest = ""
	b.VotingSnapshotEpoch = 0
	b.ConsensusHash = common.Hash{}
	b.CommitteeCertificate = ""
	b.StateFingerprint = ""
}

// contentKey identifies a body by what a re-proposal keeps of it.
func contentKey(b *config.ZKBlock) (string, error) {
	cp := *b
	ClearRoundFields(&cp)
	raw, err := json.Marshal(&cp)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// fetchLockedBody asks every signer of the prepare certificate high, at once
// and under one deadline, for the block it names, and keeps a body only when
// f+1 of them returned the same verified copy: the certificate binds the
// transactions, header and consensus fields, and f+1 identical copies include
// one from an honest member for the fields it does not bind (state root,
// proof, gas). f is that of the committee seated for the certificate's
// period.
func fetchLockedBody(height uint64, prevHash []byte, high *locking.PQC) (*config.ZKBlock, error) {
	c, err := lockingVerifierFor(prevHash).Committee(height, high.Period)
	if err != nil {
		return nil, fmt.Errorf("committee for h=%d p=%d: %w", height, high.Period, err)
	}
	need := (len(c.Members)-1)/3 + 1
	ctx, cancel := context.WithTimeout(context.Background(), lockingBodyFetchTimeout)
	defer cancel()

	type answer struct {
		signer string
		b      *config.ZKBlock
		err    error
	}
	answers := make(chan answer, len(high.Votes))
	// Requests still running when a body is chosen end with ctx; they use
	// these copies, not the package seams.
	request, check := lockingBodyRequest, lockingBodyCheck
	asked := 0
	var errs []error
	for _, vt := range high.Votes {
		pid, err := peer.Decode(vt.Signer)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", vt.Signer, err))
			continue
		}
		asked++
		go func(signer string, pid peer.ID) {
			defer func() {
				if r := recover(); r != nil {
					answers <- answer{signer: signer, err: fmt.Errorf("panic: %v", r)}
				}
			}()
			b, err := request(ctx, pid, height, high.BlockHash)
			if err == nil {
				err = check(b, prevHash, high)
			}
			answers <- answer{signer: signer, b: b, err: err}
		}(vt.Signer, pid)
	}
	agree := map[string][]string{}
	bodies := map[string]*config.ZKBlock{}
	for i := 0; i < asked; i++ {
		var a answer
		select {
		case a = <-answers:
		case <-ctx.Done():
			errs = append(errs, fmt.Errorf("deadline after %d of %d answers", i, asked))
			return nil, errors.Join(errs...)
		}
		if a.err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", a.signer, a.err))
			continue
		}
		key, err := contentKey(a.b)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", a.signer, err))
			continue
		}
		agree[key] = append(agree[key], a.signer)
		bodies[key] = a.b
		if len(agree[key]) < need {
			continue
		}
		if err := saveLockedBlock(a.b); err != nil {
			return nil, fmt.Errorf("store fetched locked block: %w", err)
		}
		logger().Info(context.Background(), "Locking: fetched the locked block's body from committee members",
			ion.Uint64("block_number", height),
			ion.String("block_hash", high.BlockHash),
			ion.Int("agreeing", len(agree[key])),
			ion.Int("needed", need),
			ion.String("function", "Sequencer.fetchLockedBody"))
		return bodies[key], nil
	}
	errs = append(errs, fmt.Errorf("fewer than %d signers returned the same verified body", need))
	return nil, errors.Join(errs...)
}
