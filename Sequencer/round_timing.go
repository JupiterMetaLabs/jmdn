package Sequencer

// Round timing (AVC paper evaluation, work item W1): the sequencer side of
// internal/roundtiming. Each Consensus is one round (Block/Server.go creates
// one per submitted block), so its timing lives on the struct. Nothing here
// changes how consensus behaves: it only observes metrics and logs one
// "round timing" line when the round ends.

import (
	"context"
	"errors"
	"net"
	"os"

	"gossipnode/config"
	"gossipnode/internal/roundtiming"
	"gossipnode/metrics"

	"github.com/JupiterMetaLabs/ion"
)

// beginRoundTiming starts timing this round.
func (consensus *Consensus) beginRoundTiming(block *config.ZKBlock) {
	if block == nil {
		return
	}
	consensus.timing = roundtiming.Begin(block.BlockNumber, block.Period, block.BlockHash.Hex())
}

// setFailReason records why this round failed, as one of the fixed
// metrics.Reason* values, beside setRejectSummary's free-text reason.
func (consensus *Consensus) setFailReason(reason string) {
	consensus.rejectMu.Lock()
	consensus.failReason = reason
	consensus.rejectMu.Unlock()
}

// setFailReasonIfUnset is setFailReason that keeps a reason already recorded
// (as setRejectSummaryIfUnset does for the text).
func (consensus *Consensus) setFailReasonIfUnset(reason string) {
	consensus.rejectMu.Lock()
	if consensus.failReason == "" {
		consensus.failReason = reason
	}
	consensus.rejectMu.Unlock()
}

// failReasonOr returns the recorded failure reason, or def if none was recorded.
func (consensus *Consensus) failReasonOr(def string) string {
	consensus.rejectMu.Lock()
	defer consensus.rejectMu.Unlock()
	if consensus.failReason == "" {
		return def
	}
	return consensus.failReason
}

// markRoundStep records a step of this round (no-op when not timed).
func (consensus *Consensus) markRoundStep(step string) {
	consensus.timing.Mark(step)
}

// finishRound ends this round's timing and logs the "round timing" line.
// Only the first call per round does anything.
func (consensus *Consensus) finishRound(ctx context.Context, outcome, reason string) {
	s, ok := consensus.timing.Finish(outcome, reason)
	if !ok {
		return
	}
	fields := []ion.Field{
		ion.Uint64("height", s.Height),
		ion.Uint64("period", s.Period),
		ion.String("block_hash", s.BlockHash),
		ion.String("outcome", s.Outcome),
		ion.String("reason", s.Reason),
		ion.Int64("total_ms", s.TotalMS),
	}
	for _, step := range metrics.ConsensusSteps {
		if ms, ok := s.StepsMS[step]; ok {
			fields = append(fields, ion.Int64(step+"_ms", ms))
		}
	}
	fields = append(fields,
		ion.Int("votes", s.Votes),
		ion.Int("votes_at_wait_end", s.VotesAtWait),
		ion.Int64("vote_p50_ms", s.VoteP50MS),
		ion.Int64("vote_p95_ms", s.VoteP95MS),
		ion.Int64("vote_max_ms", s.VoteMaxMS),
		ion.String("vote_ms", s.VoteDetail),
	)
	for _, o := range metrics.ConsensusResultOutcomes {
		fields = append(fields, ion.Int("results_"+o, s.Results[o]))
	}
	fields = append(fields,
		ion.String("result_ms", s.ResultDetail),
		ion.String("function", "Consensus.finishRound"),
	)
	logger().Info(ctx, "round timing", fields...)
}

// readOutcome classifies a failed result read as a timeout or an error.
func readOutcome(err error) string {
	if errors.Is(err, os.ErrDeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		return metrics.ResultTimeout
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return metrics.ResultTimeout
	}
	return metrics.ResultError
}
