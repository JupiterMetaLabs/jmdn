package Sequencer

// Event-driven result collection (AVC paper W3; "consensus under 5 s" design
// doc-W2 and the handover's "stop waiting for every member"). Both behaviours
// are local settings whose defaults are today's: a 15 s wait before asking
// for results, and waiting for every committee member's answer.

import (
	"context"
	"sync"
	"time"

	BLS_Signer "gossipnode/AVC/BuddyNodes/MessagePassing/BLS_Signer"
	"gossipnode/Sequencer/common"
	"gossipnode/config"
	"gossipnode/config/GRO"
	"gossipnode/config/settings"
	"gossipnode/messaging"

	"github.com/JupiterMetaLabs/ion"
	"github.com/libp2p/go-libp2p/core/peer"
)

// defaultVoteCollectionWait is the wait before asking for results when the
// setting is unset.
const defaultVoteCollectionWait = 15 * time.Second

// voteCollectionWait is consensus.vote_collection_wait (default 15 s).
func voteCollectionWait() time.Duration {
	if settings.IsLoaded() {
		if w := settings.Get().Consensus.VoteCollectionWait; w > 0 {
			return w
		}
	}
	return defaultVoteCollectionWait
}

// resultQuorumGrace is consensus.result_quorum_grace (0 = wait for all).
func resultQuorumGrace() time.Duration {
	if settings.IsLoaded() {
		if g := settings.Get().Consensus.ResultQuorumGrace; g > 0 {
			return g
		}
	}
	return 0
}

// resultsCertify reports whether results already pass the check the round
// applies to them afterwards: the prepare certificate at a locked height
// (lockingCommitRound), else the block certificate (VerifyConsensusWithBLS ->
// messaging.VerifyCertificateForRound). Only verified, seated answers count,
// so a forged or unseated answer can never make collection stop early.
func (consensus *Consensus) resultsCertify(results []BLS_Signer.BLSresponse) bool {
	if consensus.ZKBlockData == nil || consensus.ZKBlockData.GetZKBlock() == nil || len(results) == 0 {
		return false
	}
	blk := consensus.ZKBlockData.GetZKBlock()
	if messaging.LockingActive(blk.BlockNumber) {
		v := lockingVerifierFor(blk.PrevHash.Bytes())
		pqc := buildPQC(blk, results)
		keepVerifiablePrepares(v, pqc)
		return v.VerifyPQC(pqc) == nil
	}
	res, err := messaging.VerifyCertificateForRound(results, blk.BlockHash.Hex(), blk.ConsensusHashHex(), blk.BlockNumber, messaging.RoundContextForBlock(blk))
	return err == nil && res.Reached
}

// collectUntilCertified asks every member for its result in parallel and
// returns once the answers so far certify (resultsCertify) plus grace, or once
// every read has returned, whichever is first. Reads still open are then
// cancelled; their answers are not used.
func (consensus *Consensus) collectUntilCertified(ctx context.Context, buddySet []peer.ID, grace time.Duration) []BLS_Signer.BLSresponse {
	results, unfinished := collectResults(ctx, buddySet, grace,
		func(rctx context.Context, id peer.ID) *BLS_Signer.BLSresponse {
			return consensus.requestVoteResultFromBuddyCtx(rctx, id)
		},
		consensus.resultsCertify,
		func(fn func(context.Context) error) {
			// GRO-tracked, so shutdown waits for the reads (cancelled below).
			if err := consensusGo(fn); err != nil {
				_ = fn(context.Background())
			}
		})
	consensus.noteCutShort(unfinished)
	return results
}

// noteCutShort records the committee members whose result read was still
// open when collection stopped at quorum: they were cut short, not absent,
// and reputation must not classify them (cutShortExcluded).
func (consensus *Consensus) noteCutShort(ids []peer.ID) {
	consensus.rejectMu.Lock()
	defer consensus.rejectMu.Unlock()
	consensus.cutShort = make(map[string]bool, len(ids))
	for _, id := range ids {
		consensus.cutShort[id.String()] = true
	}
}

// cutShortExcluded returns committee without the members cut short by the
// stop at quorum, and how many were removed.
func (consensus *Consensus) cutShortExcluded(committee []string) ([]string, int) {
	consensus.rejectMu.Lock()
	defer consensus.rejectMu.Unlock()
	if len(consensus.cutShort) == 0 {
		return committee, 0
	}
	out := make([]string, 0, len(committee))
	for _, id := range committee {
		if !consensus.cutShort[id] {
			out = append(out, id)
		}
	}
	return out, len(committee) - len(out)
}

// consensusGo runs fn on the consensus GRO.
var consensusGo = func(fn func(context.Context) error) error {
	return goOnLocalGRO(GRO.SequencerVoteCollectionThread, fn)
}

// collectResults is collectUntilCertified without the network, for tests.
// request asks one member (it must return when its context is cancelled);
// certify judges the answers so far; spawn runs a function in the background.
func collectResults(
	ctx context.Context,
	members []peer.ID,
	grace time.Duration,
	request func(context.Context, peer.ID) *BLS_Signer.BLSresponse,
	certify func([]BLS_Signer.BLSresponse) bool,
	spawn func(func(context.Context) error),
) (results []BLS_Signer.BLSresponse, unfinished []peer.ID) {
	collectCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		mu        sync.Mutex
		collected = make([]BLS_Signer.BLSresponse, 0, len(members))
		finished  = make(map[peer.ID]bool, len(members))
		closed    bool
	)
	arrived := make(chan struct{}, len(members))
	for _, id := range members {
		id := id
		spawn(func(groCtx context.Context) error {
			// Stop the read on shutdown as well as when collection ends.
			rctx, stop := context.WithCancel(collectCtx)
			defer stop()
			undo := context.AfterFunc(groCtx, stop)
			defer undo()

			r := request(rctx, id)
			// The PeerID becomes the certificate entry and the reward
			// recipient: keep only answers naming the member asked.
			if r != nil && r.PeerID != id.String() {
				logger().Warn(ctx, "Dropping vote result whose PeerID does not match the queried committee member",
					ion.String("queried", id.String()),
					ion.String("claimed", r.PeerID),
					ion.String("function", "Consensus.collectResults"))
				r = nil
			}
			mu.Lock()
			if !closed {
				finished[id] = true
				if r != nil {
					collected = append(collected, *r)
				}
			}
			mu.Unlock()
			arrived <- struct{}{}
			return nil
		})
	}

	snapshot := func() []BLS_Signer.BLSresponse {
		mu.Lock()
		defer mu.Unlock()
		out := make([]BLS_Signer.BLSresponse, len(collected))
		copy(out, collected)
		return out
	}

	var graceC <-chan time.Time
	for received := 0; received < len(members); {
		select {
		case <-arrived:
			received++
			if graceC == nil && certify(snapshot()) {
				graceC = time.After(grace)
			}
		case <-graceC:
			received = len(members) // stop waiting
		case <-ctx.Done():
			received = len(members)
		}
	}

	mu.Lock()
	closed = true
	results = make([]BLS_Signer.BLSresponse, len(collected))
	copy(results, collected)
	for _, id := range members {
		if !finished[id] {
			unfinished = append(unfinished, id)
		}
	}
	mu.Unlock()
	return results, unfinished
}

// goOnLocalGRO runs fn on the sequencer's local GRO, creating it if needed (as
// the rest of the round does).
func goOnLocalGRO(name string, fn func(context.Context) error) error {
	if common.LocalGRO == nil {
		g, err := common.InitializeGRO(GRO.SequencerConsensusLocal)
		if err != nil {
			return err
		}
		common.LocalGRO = g
	}
	return common.LocalGRO.Go(name, fn)
}

// voteCollectionEarly is consensus.vote_collection_early (default on).
func voteCollectionEarly() bool {
	if settings.IsLoaded() {
		return settings.Get().Consensus.VoteCollectionEarly
	}
	return true
}

// votePollInterval is how often the early vote wait checks the vote set.
const votePollInterval = 100 * time.Millisecond

// votesInOrTimeout returns a channel closed when a vote from every expected
// voter has arrived (consensus.vote_collection_early), or after max, or at
// shutdown. Expected voters are the tally's voter set for this height
// (messaging.AuthorizedVotersForTallyAtHeight), without this node: the same
// set the committee counts against. When that set cannot be resolved the
// wait is simply max, as before.
func (consensus *Consensus) votesInOrTimeout(ctx context.Context, max time.Duration) <-chan struct{} {
	done := make(chan struct{})
	var voters map[string]string
	if voteCollectionEarly() && consensus.ZKBlockData != nil && consensus.ZKBlockData.GetZKBlock() != nil {
		if v, err := votersForHeight(consensus.ZKBlockData.GetZKBlock().BlockNumber); err == nil {
			voters = v
		}
	}
	self := ""
	if consensus.Host != nil {
		self = consensus.Host.ID().String()
	}
	ew := newEnoughWait()
	go func() {
		defer close(done)
		reason := ""
		have, expected := 0, 0
		waitVotes(ctx, max, votePollInterval, func() bool {
			have, expected = consensus.timing.VotesFromCount(voters, self)
			var end bool
			end, reason = ew.done(time.Now(), have, expected)
			return end
		})
		switch reason {
		case "all":
			logger().Info(ctx, "Vote wait ended early: every expected voter's vote arrived",
				ion.Int("expected_voters", expected),
				ion.String("function", "Consensus.votesInOrTimeout"))
		case "enough":
			logger().Info(ctx, "Vote wait ended early: enough voters voted (vote_wait_enough)",
				ion.Int("votes", have),
				ion.Int("expected_voters", expected),
				ion.Int("enough", config.EnoughVoters(expected, ew.missingPct)),
				ion.String("function", "Consensus.votesInOrTimeout"))
		}
	}()
	return done
}

// enoughWait is the sequencer's early-end rule for one vote wait: every
// expected vote in, or (consensus.vote_wait_enough) config.EnoughVoters of
// them held for the grace. Pure apart from its own clock reading.
type enoughWait struct {
	on         bool
	grace      time.Duration
	missingPct int       // consensus.vote_wait_missing_percent
	since      time.Time // when "enough" first held; zero until then
}

func newEnoughWait() *enoughWait {
	w := &enoughWait{grace: 500 * time.Millisecond, missingPct: 10}
	if settings.IsLoaded() {
		c := settings.Get().Consensus
		w.on = c.VoteWaitEnough
		if c.VoteWaitEnoughGrace >= 0 {
			w.grace = c.VoteWaitEnoughGrace
		}
		w.missingPct = c.VoteWaitMissingPercent
	}
	return w
}

// done reports whether the wait may end now, and why ("all" or "enough").
func (w *enoughWait) done(now time.Time, have, expected int) (bool, string) {
	if expected <= 0 {
		return false, ""
	}
	if have >= expected {
		return true, "all"
	}
	if !w.on || have < config.EnoughVoters(expected, w.missingPct) {
		return false, ""
	}
	if w.since.IsZero() {
		w.since = now
	}
	if now.Sub(w.since) >= w.grace {
		return true, "enough"
	}
	return false, ""
}

// votersForHeight is messaging.AuthorizedVotersForTallyAtHeight; a seam for tests.
var votersForHeight = messaging.AuthorizedVotersForTallyAtHeight

// waitVotes returns when allIn reports true (checked every step), after max,
// or when ctx ends.
func waitVotes(ctx context.Context, max, step time.Duration, allIn func() bool) {
	limit := time.NewTimer(max)
	defer limit.Stop()
	tick := time.NewTicker(step)
	defer tick.Stop()
	for {
		if allIn() {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-limit.C:
			return
		case <-tick.C:
		}
	}
}
