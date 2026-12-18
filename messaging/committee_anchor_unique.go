package messaging

// One valid pool snapshot per anchor block (W2, active from the vote-rules
// height L1 or the locking height L2, whichever comes first).
//
// Before L2 an anchor block may carry ANY seed-signed snapshot whose epoch
// does not go backwards. Many such snapshots exist, so the sequencer could
// choose the pool (and with it the committees of the next selection period).
//
// From then on the choice is fixed by the block itself. It must start no
// later than L1: from L1 the 2/3 vote rule takes N from the anchored pool,
// so a chosen pool would also choose N. An anchor block carries
// either:
//
//   - a snapshot whose epoch is the committee epoch of the block's own
//     timestamp (EpochForTime(Timestamp, consensus.committee_epoch_seconds)),
//     or
//   - exactly the previous anchor's snapshot (same hash), when the seed is
//     unreachable, so the chain stays live and the pool stays the same.
//
// The timestamp is covered by the certificate (every locked height is
// header-bound), is never below the parent's and never far in the future, so
// every node, live or syncing later, derives the same expected epoch. The
// seed signs one snapshot per epoch (seednode side), which leaves one valid
// fresh snapshot per anchor.

import (
	"context"
	"fmt"

	"gossipnode/config/settings"
	"gossipnode/metrics"
	seedcommittee "gossipnode/seednode/committee"

	"github.com/JupiterMetaLabs/ion"
)

// anchorUniqueActive reports whether the one-snapshot rule applies at height:
// from consensus.vote_rules_v2_from_height (L1) or the locking height (L2),
// whichever comes first.
func anchorUniqueActive(height uint64) bool {
	if LockingActive(height) {
		return true
	}
	from := anchorVoteRulesFromHeight()
	return from > 0 && height >= from
}

// anchorVoteRulesFromHeight is consensus.vote_rules_v2_from_height; a seam for
// tests.
var anchorVoteRulesFromHeight = func() uint64 {
	if !settings.IsLoaded() {
		return 0
	}
	return settings.Get().Consensus.VoteRulesV2FromHeight
}

func committeeEpochSeconds() int64 {
	if settings.IsLoaded() {
		if s := settings.Get().Consensus.CommitteeEpochSeconds; s > 0 {
			return s
		}
	}
	return seedcommittee.DefaultCommitteeEpochSeconds
}

// expectedAnchorEpoch is the snapshot epoch an anchor block with this
// timestamp must carry when it does not re-carry the previous snapshot.
func expectedAnchorEpoch(timestamp int64) uint64 {
	return seedcommittee.EpochForTime(timestamp, committeeEpochSeconds())
}

// anchorUniqueError checks the one-snapshot rule for an anchor block at a
// height where it is active. prev is the previous anchor's snapshot (nil for
// the first anchor).
func anchorUniqueError(height uint64, timestamp int64, snap, prev *seedcommittee.CommitteeSnapshot) error {
	if prev != nil && AnchorSnapshotHash(snap) == AnchorSnapshotHash(prev) {
		return nil // re-carried previous pool
	}
	if want := expectedAnchorEpoch(timestamp); snap.Epoch != want {
		return fmt.Errorf("anchor block %d: snapshot epoch %d is not the epoch %d of the block's timestamp %d, and it is not the previous anchor's snapshot",
			height, snap.Epoch, want, timestamp)
	}
	return nil
}

// anchorChoiceKind names the sequencer's residual choice an accepted anchor
// used, if any.
const (
	anchorChoiceNone      = ""
	anchorChoiceRecarried = "recarried" // previous snapshot instead of this hour's
	anchorChoiceHourEdge  = "hour_edge" // timestamp just after an hour boundary
)

// anchorMaxFutureSeconds is the allowed future drift of a block timestamp
// (consensus.block_timestamp_max_future_seconds, 15 s when unset).
func anchorMaxFutureSeconds() int64 {
	if settings.IsLoaded() {
		if s := settings.Get().Consensus.BlockTimestampMaxFutureSeconds; s > 0 {
			return int64(s)
		}
	}
	return 15
}

// anchorChoices lists the residual choices an accepted anchor block used:
// re-carrying the previous snapshot (two snapshots to pick from, which
// roughly doubles the sequencer's pick of committees), and a timestamp within
// the future drift after an hour boundary (the timestamp then also picked
// the hour). Pure, for tests.
func anchorChoices(timestamp int64, snap, prev *seedcommittee.CommitteeSnapshot) []string {
	var out []string
	if prev != nil && AnchorSnapshotHash(snap) == AnchorSnapshotHash(prev) {
		out = append(out, anchorChoiceRecarried)
	}
	if e := committeeEpochSeconds(); timestamp >= 0 && timestamp%e < anchorMaxFutureSeconds() {
		out = append(out, anchorChoiceHourEdge)
	}
	return out
}

// noteAnchorChoices counts and logs the residual choices of an accepted
// anchor block (where the one-snapshot rule applies).
func noteAnchorChoices(height uint64, timestamp int64, snap, prev *seedcommittee.CommitteeSnapshot) {
	for _, c := range anchorChoices(timestamp, snap, prev) {
		switch c {
		case anchorChoiceRecarried:
			metrics.CommitteeAnchorRecarriedTotal.Inc()
		case anchorChoiceHourEdge:
			metrics.CommitteeAnchorHourEdgeTotal.Inc()
		}
		broadcastLogger().Warn(context.Background(), "committee anchor: accepted an anchor that used one of the sequencer's residual snapshot choices",
			ion.String("choice", c), ion.Uint64("height", height), ion.Int64("timestamp", timestamp),
			ion.Uint64("snapshot_epoch", snap.Epoch))
	}
}
