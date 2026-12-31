package Sequencer

import (
	"context"
	"encoding/json"
	"time"

	BLS_Signer "gossipnode/AVC/BuddyNodes/MessagePassing/BLS_Signer"
	"gossipnode/config/settings"
	"gossipnode/messaging"
	"gossipnode/metrics"

	"github.com/JupiterMetaLabs/ion"
	"github.com/libp2p/go-libp2p/core/peer"
)

// lockingCommitGrace is consensus.locking_commit_grace (0 = wait for all).
func lockingCommitGrace() time.Duration {
	if settings.IsLoaded() {
		if g := settings.Get().Consensus.LockingCommitGrace; g > 0 {
			return g
		}
	}
	return 0
}

// commitFromAnswer is the COMMIT in one member's locking answer, or nil when
// the answer is not an agreeing, signed COMMIT from the member asked. The
// response's PeerID becomes the certificate entry and the reward recipient,
// so only answers naming the peer asked are kept.
func commitFromAnswer(pid peer.ID, ans map[string]json.RawMessage) *BLS_Signer.BLSresponse {
	var r BLS_Signer.BLSresponse
	if err := json.Unmarshal(ans["bls"], &r); err != nil || !r.Agree || r.Signature == "" {
		return nil
	}
	if r.PeerID != pid.String() {
		return nil
	}
	return &r
}

// commitsCertify reports whether the COMMITs so far already form the block
// certificate: the same check VerifyConsensusWithBLS applies to them after the
// commit round (messaging.VerifyCertificateForRound). Only verified, seated
// signatures count, so a forged or unseated answer cannot stop collection.
func (consensus *Consensus) commitsCertify(commits []BLS_Signer.BLSresponse) bool {
	if consensus.ZKBlockData == nil || consensus.ZKBlockData.GetZKBlock() == nil || len(commits) == 0 {
		return false
	}
	blk := consensus.ZKBlockData.GetZKBlock()
	res, err := messaging.VerifyCertificateForRound(commits, blk.BlockHash.Hex(), blk.ConsensusHashHex(), blk.BlockNumber, messaging.RoundContextForBlock(blk))
	return err == nil && res.Reached
}

// collectCommitsWith asks every peer for its COMMIT in parallel (ask) and
// returns once the COMMITs so far certify plus grace, or once every request
// has ended. Requests still open are cancelled and returned as cutShort.
// onErr sees each request that failed on its own (not by the cancel).
func collectCommitsWith(
	ctx context.Context,
	peers []peer.ID,
	grace time.Duration,
	ask func(context.Context, peer.ID) (map[string]json.RawMessage, error),
	certify func([]BLS_Signer.BLSresponse) bool,
	spawn func(func(context.Context) error),
	onErr func(peer.ID, error),
) (commits []BLS_Signer.BLSresponse, cutShort []peer.ID) {
	return collectResults(ctx, peers, grace,
		func(rctx context.Context, pid peer.ID) *BLS_Signer.BLSresponse {
			ans, err := ask(rctx, pid)
			if err != nil {
				if onErr != nil && rctx.Err() == nil {
					onErr(pid, err)
				}
				return nil
			}
			return commitFromAnswer(pid, ans)
		},
		certify, spawn)
}

// collectCommitsUntilCertified is the COMMIT fan-out that stops at quorum
// (consensus.locking_commit_grace > 0). Each request reads with
// lockingRequestTimeout as its real limit. Members cut short are not added to
// the reputation cut-short set: reputation at a locked height is classified
// against the PREPARE answers (reputationResponses), which they gave.
func (consensus *Consensus) collectCommitsUntilCertified(ctx context.Context, peers []peer.ID, payload map[string]interface{}, grace time.Duration) ([]BLS_Signer.BLSresponse, []peer.ID) {
	defer func(start time.Time) {
		metrics.LockingPhaseSeconds.WithLabelValues(metrics.LockingPhaseLabel(metrics.LockingPhaseCommit), metrics.LockingRoleSequencer).Observe(time.Since(start).Seconds())
	}(time.Now())
	return collectCommitsWith(ctx, peers, grace,
		func(rctx context.Context, pid peer.ID) (map[string]json.RawMessage, error) {
			return consensus.requestLockingPhaseRead(rctx, pid, payload, true)
		},
		consensus.commitsCertify,
		func(fn func(context.Context) error) {
			// GRO-tracked, so shutdown waits for the requests (cancelled on return).
			if err := consensusGo(fn); err != nil {
				_ = fn(context.Background())
			}
		},
		func(pid peer.ID, err error) {
			logger().Warn(ctx, "Locking request not answered",
				ion.String("peer_id", pid.String()),
				ion.String("phase", "commit"),
				ion.String("error", err.Error()),
				ion.String("function", "Consensus.collectCommitsUntilCertified"))
		})
}
