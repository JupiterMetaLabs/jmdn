package Sequencer

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"

	"gossipnode/AVC/BuddyNodes/MessagePassing"
	BLS_Signer "gossipnode/AVC/BuddyNodes/MessagePassing/BLS_Signer"
	"gossipnode/Pubsub"
	"gossipnode/Pubsub/Subscription"
	"gossipnode/Sequencer/Alerts"
	"gossipnode/Sequencer/RejectionReport"
	"gossipnode/Sequencer/Triggers/Maps"
	"gossipnode/Sequencer/helper"
	"gossipnode/config"
	PubSubMessages "gossipnode/config/PubSubMessages"
	"gossipnode/config/PubSubMessages/Cache"
	"gossipnode/config/settings"
	"gossipnode/internal/proposalguard"
	"gossipnode/internal/roundtiming"
	"gossipnode/messaging"
	"gossipnode/metrics"
	"gossipnode/seednode"
	seedcommittee "gossipnode/seednode/committee"

	"github.com/JupiterMetaLabs/ion"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
)

// This file will maintain the state machine for the consensus
// this help to make code maintainable, understandable and durable in changing the states
// also help to make consensus to be idiomatic and properly locked and unlocked
// Use state machine design pattern to make the code more maintainable and understandable
type PeerList struct {
	MainPeers   []peer.ID
	BackupPeers []peer.ID
}
type Consensus struct {
	mu              *sync.RWMutex
	Channel         string
	PeerList        PeerList
	Host            host.Host
	gossipnode      *Pubsub.StructGossipPubSub
	ListenerNode    *MessagePassing.StructListener
	ResponseHandler *ResponseHandler
	ZKBlockData     *PubSubMessages.ConsensusMessage
	// Guards to prevent infinite loops
	isProcessingVotes  bool
	processedBlockHash string

	// lastRejectSummary is a SHORT one-line reason the most recent round failed
	// consensus; lastRejectDetail is an optional compact secondary line (e.g.
	// per-buddy rejection reasons). Both are set by VerifyConsensusWithBLS and
	// surfaced in the "block rejected" alert. Guarded by rejectMu.
	rejectMu          sync.Mutex
	lastRejectSummary string
	lastRejectDetail  string
	// failReason is the round's failure as one fixed metrics.Reason* value,
	// for jmdn_consensus_round_seconds (round_timing.go). Guarded by rejectMu.
	failReason string

	// cutShort holds the committee members whose result read was cancelled
	// when collection stopped at quorum (result_collection.go): excluded from
	// reputation, which would otherwise count them Absent. Guarded by rejectMu.
	cutShort map[string]bool

	// timing times this round's steps (round_timing.go); nil-safe.
	timing *roundtiming.Round
}

// setRejectSummary records a short one-line reason (and optional compact detail)
// for why the current round failed consensus.
func (c *Consensus) setRejectSummary(summary, detail string) {
	c.rejectMu.Lock()
	c.lastRejectSummary = summary
	c.lastRejectDetail = detail
	c.rejectMu.Unlock()
}

// setRejectSummaryIfUnset records a reason only when none is already set for
// this round, so a specific earlier reason (e.g. lockingCommitRound's "no
// prepare certificate") survives a later, more generic one. takeRejectSummary
// clears the summary at the end of every failed round, so this is empty at the
// start of each round. (#2)
func (c *Consensus) setRejectSummaryIfUnset(summary, detail string) {
	c.rejectMu.Lock()
	if c.lastRejectSummary == "" {
		c.lastRejectSummary = summary
		c.lastRejectDetail = detail
	}
	c.rejectMu.Unlock()
}

// takeRejectSummary returns and clears the last recorded reason + detail.
func (c *Consensus) takeRejectSummary() (summary, detail string) {
	c.rejectMu.Lock()
	defer c.rejectMu.Unlock()
	summary, detail = c.lastRejectSummary, c.lastRejectDetail
	c.lastRejectSummary, c.lastRejectDetail = "", ""
	return
}

// @constructor function
/*
This function creates a new consensus instance.
What it does:
- Creates a new response handler
- Sets the peer list, host, channel, and response handler
*/
func NewConsensus(peerList PeerList, host host.Host) *Consensus {
	responseHandler := NewResponseHandler()

	// Build the consensus instance first so the eligibility source can read this
	// round's ACTUAL voting committee (the main peers) at call time.
	c := &Consensus{
		PeerList:        peerList,
		Host:            host,
		Channel:         config.PubSub_ConsensusChannel,
		ResponseHandler: responseHandler,
		mu:              &sync.RWMutex{},
	}

	// Wire the committee eligibility source. The messaging verifier
	// subtracts the operator block_buddy blocklist and fails closed if this
	// source is absent or errors.
	//
	// Legacy source: the round's MAIN peers (the peers that actually vote), NOT
	// main+backup. This is critical for the 2f+1 threshold: with MaxMainPeers=7
	// main + MaxBackupPeers=5 backup, sourcing all 12 makes VerifyCertificate
	// require 2f+1 over 12 = 7, but only the 7 main peers vote — so any missing
	// main vote could never reach quorum. Read the live
	// MainPeers at call time (populated during Consensus.Start). Fall back to a
	// main-sized getBuddy query only if MainPeers isn't populated yet.
	// Legacy source carries NO peer_id↔bls_pub binding (empty values), so the
	// verifier enforces peer_id membership only — the key binding is available
	// only via the authenticated snapshot below.
	// (epoch, pinned) are ignored here: the legacy source is a per-node live view
	// with no epoch concept at all. That is exactly why v2 refuses to run on it
	// (ErrLegacySourceUnderV2) — seed-ranking a set the nodes already disagree
	// about would still diverge. A pinned request cannot be honoured by this
	// source, so require_pinned_committee must not be set alongside it.
	legacyBuddySource := func(_ uint64, _ bool) (map[string]string, error) {
		if main := c.PeerList.MainPeers; len(main) > 0 {
			set := make(map[string]string, len(main))
			for _, pid := range main {
				set[pid.String()] = ""
			}
			return set, nil
		}
		buddies, err := helper.QueryBuddyNodes()
		if err != nil {
			return nil, err
		}
		unique := helper.GetUniqueBuddyPeers(buddies)
		set := make(map[string]string)
		for i, b := range unique {
			if i >= config.MaxMainPeers { // scope to the voting-committee size
				break
			}
			set[b.PeerID.String()] = ""
		}
		return set, nil
	}

	// Committee-source: when the operator pins the seed authority key, the
	// eligible set is the seed-AUTHENTICATED epoch snapshot (verified against the
	// pinned authority), not the raw getBuddy list. Because eligibility IS the
	// committee, VerifyCertificate then enforces committee ⊆ snapshot at the
	// tally. Fail-closed: if the seed client can't be built we refuse rather than
	// fall back to an unauthenticated list.
	if !WireCommitteeSources(host) {
		messaging.SetCommitteeEligibilitySource(legacyBuddySource)
		// No pinned seed snapshot => no authenticated reward-address map. Leave the
		// reward source UNSET so that if reward_split_enabled is turned on without an
		// authenticated committee source, R4/R5 fail closed (rewardAddressesForBlock
		// errors) rather than silently splitting to nobody.
	}

	return c
}

// WireCommitteeSources registers the committee-eligibility and reward-address
// sources from the pinned, seed-authenticated epoch snapshot. Both derive from
// the SAME snapshot, so R4 (the sequencer populating block.FeeRecipients) and R5
// (every node validating it) agree by construction.
//
// It returns false when no pinned authority + seednode pair is configured,
// leaving BOTH sources untouched so the caller can install its own fallback
// (NewConsensus installs the legacy buddy source for eligibility and
// deliberately leaves the reward source unset, so reward_split_enabled fails
// closed rather than splitting to nobody).
//
// CALL THIS AT STARTUP. It used to live inline in NewConsensus, which is only
// reached from the block-production path — and reached there AFTER
// attachAVCConsensusFields, which needs the reward source. On the sequencer
// (fastsync.enable_catchup=false, so main.go's validator wiring is skipped) the
// first block therefore failed with "reward-address source not configured (fail
// closed)", returned 503 before NewConsensus ran, and the source was never wired
// for the life of the process — every subsequent block failed identically.
// main.go now calls this at startup for the sequencer; NewConsensus still calls
// it so other entry points keep working, and re-wiring is harmless.
func WireCommitteeSources(host host.Host) bool {
	cfg := settings.Get()

	// Register this node's libp2p identity key to sign committee-selection
	// (ListBuddy) requests. The seed serves selection only to the sequencer
	// PeerID it has configured and refuses all other callers. Done before the
	// pinned check, and regardless of the outcome, exactly as when this lived
	// inline in NewConsensus.
	if host != nil {
		if sk := host.Peerstore().PrivKey(host.ID()); sk != nil {
			seednode.SetSequencerSignKey(sk)
		}
	}

	pinned := cfg.Consensus.SeedAuthorityBLSPub
	if pinned == "" || cfg.Network.SeedNode == "" {
		return false
	}

	sc, err := seednode.NewClient(cfg.Network.SeedNode)
	if err != nil {
		// Fail closed: refuse rather than fall back to an unauthenticated list.
		initErr := err
		messaging.SetCommitteeEligibilitySource(func(_ uint64, _ bool) (map[string]string, error) {
			return nil, fmt.Errorf("committee source: seed client init failed (fail closed): %w", initErr)
		})
		messaging.SetRewardAddressSource(func() (map[string]string, error) {
			return nil, fmt.Errorf("reward-address source: seed client init failed (fail closed): %w", initErr)
		})
		return true
	}

	messaging.SetCommitteeEligibilitySource(sc.CommitteeEligibility(pinned, cfg.Consensus.CommitteeEpochSeconds))
	messaging.SetRewardAddressSource(sc.RewardAddresses(pinned, cfg.Consensus.CommitteeEpochSeconds))
	// W1: where this proposer gets the seed's CURRENT signed snapshot to carry
	// on committee-anchor blocks. messaging.BuildCommitteeAnchor verifies it
	// against the pinned authority before use.
	messaging.SetCommitteeAnchorSource(func(ctx context.Context) (*seedcommittee.CommitteeSnapshot, error) {
		return sc.FetchCommitteeSnapshot(ctx, 0)
	})
	if messaging.CommitteeAnchoringEnabled() {
		// Start-up check, off the start-up path: surfaces a wrong pinned seed
		// authority or an unreachable seed long before the first anchor height.
		go func() {
			if epoch, n, perr := messaging.PreflightCommitteeAnchorSource(); perr != nil {
				logger().Error(context.Background(), "committee anchor preflight FAILED - fix before the chain reaches consensus.committee_anchor_activation_height", perr)
			} else {
				logger().Info(context.Background(), "committee anchor preflight OK: seed snapshot verifies against the pinned authority",
					ion.Uint64("seed_epoch", epoch), ion.Int("members", n))
			}
		}()
	}
	return true
}

/*
This function warms up the consensus.
What it does:
- Check the issues with Consensus:host, peerlist.mainpeers, peerlist.backuppeers
- Initlize the loggers
- Clear the vote cache
- Clear the cache
- Query the buddy nodes from the NodeSelectionRouter
- Deduplicate by Buddy_PeerMultiaddr
*/
func (consensus *Consensus) warmup(ctx context.Context) ([]PubSubMessages.Buddy_PeerMultiaddr, error) {

	if consensus.Host == nil {
		return nil, fmt.Errorf("host is nil")
	}

	if consensus.PeerList.MainPeers == nil {
		return nil, fmt.Errorf("main peers list is nil")
	}

	if consensus.PeerList.BackupPeers == nil {
		return nil, fmt.Errorf("backup peers list is nil")
	}

	Maps.ClearVoteResults()
	Cache.ClearCache()

	logger().Info(ctx, "Cleared previous round vote results at start of consensus round",
		ion.String("function", "Consensus.warmup"))

	buddies, errMSG := helper.QueryBuddyNodes()
	if errMSG != nil {
		return nil, fmt.Errorf("failed to query buddy nodes: %v", errMSG)
	}

	logger().Info(ctx, "Queried buddy node candidates from NodeSelectionRouter",
		ion.Int("candidates", len(buddies)),
		ion.String("function", "Consensus.warmup"))

	// Deduplicate buddies by peer.ID (buddies may have multiple multiaddrs per peer)
	candidates := helper.GetUniqueBuddyPeers(buddies)

	logger().Info(ctx, "got candidates after deduplication",
		ion.Int("candidates", len(candidates)),
		ion.String("function", "Consensus.warmup"))

	return candidates, nil
}

// State change function
/*
This function populates the peer list.
What it does:
- Populates the peer list with the main candidates and backup candidates
*/
func (consensus *Consensus) PopulatePeerList(MainCandidates []PubSubMessages.Buddy_PeerMultiaddr, BackupCandidates []PubSubMessages.Buddy_PeerMultiaddr) error {
	consensus.mu.Lock()
	defer consensus.mu.Unlock()

	// Clear the peer list
	consensus.PeerList.MainPeers = make([]peer.ID, 0, len(MainCandidates))
	consensus.PeerList.BackupPeers = make([]peer.ID, 0, len(BackupCandidates))

	for _, candidate := range MainCandidates {
		consensus.PeerList.MainPeers = append(consensus.PeerList.MainPeers, candidate.PeerID)
	}

	for _, candidate := range BackupCandidates {
		consensus.PeerList.BackupPeers = append(consensus.PeerList.BackupPeers, candidate.PeerID)
	}

	return nil
}

// State change function
/*
This function sets the gossipnode.
What it does:
- Sets the gossipnode with the channel
*/
func (consensus *Consensus) SetGossipnode(channel protocol.ID) error {
	consensus.mu.Lock()
	defer consensus.mu.Unlock()

	// Clear the gossipnode
	consensus.gossipnode = nil

	var err error
	consensus.gossipnode, err = Pubsub.NewGossipPubSub(consensus.Host, channel)
	if err != nil {
		return fmt.Errorf("failed to create pubsub: %v", err)
	}

	return nil
}

// State change function
/*
This function sets the zkblock data.
What it does:
- Sets the zkblock data with the zkblock and buddies
*/
func (consensus *Consensus) SetZKBlockData(zkblock *config.ZKBlock, buddies []PubSubMessages.Buddy_PeerMultiaddr) error {
	consensus.mu.Lock()
	defer consensus.mu.Unlock()

	// Clear the zkblock data
	consensus.ZKBlockData = nil

	// F1: the peers ASKED to vote must be the peers the verifier will COUNT.
	//
	// Without this, `buddies` is whatever the per-node VRF shuffle returned while
	// VerifyCertificateForRound tallies against messaging.SelectCommittee - two
	// sources, and at pool > k they disagree. Every seated member could sign and
	// the certificate would still fall short, because the signers were never the
	// seated ones. That is the observed halt.
	//
	// Under v2 the seated set decides. A seated member with no known multiaddr is
	// dropped from the wire list but still counts toward n, which is the correct
	// BFT reading: quorum is 2f+1 of the committee, not of whoever was reachable.
	if messaging.CommitteeV2Enabled {
		rc := messaging.RoundContextForBlock(zkblock)
		seated, selErr := messaging.SeatedPeerIDs(rc)
		if selErr != nil {
			// Fail closed. Falling back to the shuffle here would reintroduce the
			// exact two-source split this replaces.
			return fmt.Errorf("committee selection failed (fail closed): %w", selErr)
		}
		kept := make([]PubSubMessages.Buddy_PeerMultiaddr, 0, len(buddies))
		reachable := make(map[string]struct{}, len(buddies))
		for _, b := range buddies {
			pid := b.PeerID.String()
			if _, ok := seated[pid]; !ok {
				continue
			}
			kept = append(kept, b)
			reachable[pid] = struct{}{}
		}
		if len(kept) < len(seated) {
			missing := make([]string, 0, len(seated)-len(reachable))
			for pid := range seated {
				if _, ok := reachable[pid]; !ok {
					missing = append(missing, pid)
				}
			}
			sort.Strings(missing)
			logger().Warn(context.Background(),
				"committee v2: seated members have no known multiaddr and cannot be asked to vote",
				ion.Int("seated", len(seated)),
				ion.Int("dialable", len(kept)),
				ion.String("missing", strings.Join(missing, ",")),
				ion.String("function", "Consensus.SetZKBlockData"))
		}
		buddies = kept
	}

	var err error
	consensus.ZKBlockData, err = helper.AddBuddyNodesToPeerList(zkblock, buddies)
	if err != nil {
		return fmt.Errorf("failed to add buddy nodes to peer list: %v", err)
	}

	return nil
}

// State change function
/*
This function broadcasts the block with BLS results and processes it locally if consensus was reached.
What it does:
- Broadcasts block with attached BLS results to all nodes
- Processes block locally (updates account balances) if consensus was reached
- This is a state-changing operation as it modifies the blockchain state
- IMPORTANT: Cleans up subscriptions after processing to prevent resource leaks
*/
func (consensus *Consensus) BroadcastAndProcessBlock(ctx context.Context, blsResults []BLS_Signer.BLSresponse, consensusReached bool) error {
	// Context for the alerts
	alert_ctx := ctx
	defer alert_ctx.Done()

	// CRITICAL FIX: Clean up subscriptions when consensus round completes (success or failure)
	// This prevents subscription accumulation over long-running consensus operations
	defer consensus.CleanupSubscriptions(ctx)

	// Work that must run after consensus.mu is released (the locking rule's
	// timeout round makes network calls). Deferred before the lock, so it
	// runs after the unlock below.
	var afterUnlock []func()
	defer func() {
		for _, f := range afterUnlock {
			f()
		}
	}()

	consensus.mu.Lock()
	defer consensus.mu.Unlock()

	if consensus.ZKBlockData == nil || consensus.ZKBlockData.GetZKBlock() == nil {
		consensus.finishRound(ctx, metrics.OutcomeFailed, metrics.ReasonCollectFailed)
		Alerts.NewAlertBuilder(alert_ctx).
			AlertName(helper.Alert_Consensus_ProcessBlockFailed_ZKBlockDataNotSet).
			Status(Alerts.AlertStatusError).
			Severity(Alerts.SeverityError).
			Description("ZKBlockData not initialized when attempting to broadcast and process block").
			Send()
		return fmt.Errorf("ZKBlockData not initialized")
	}

	block := consensus.ZKBlockData.GetZKBlock()

	// A submitted block this round replaced with the height's locked block is
	// reported now: the submit call returned long ago, so the orchestrator's
	// INCLUDED write cannot overwrite the report.
	flushSupersededReports(block.BlockNumber)

	// Determine extra data for broadcast
	extraData := map[string]string{}
	if !consensusReached {
		extraData["status"] = "rejected"
	} else {
		extraData["status"] = "accepted"
	}

	if consensusReached {
		// Apply the block LOCALLY FIRST, and broadcast to peers only AFTER the
		// sequencer has durably committed it. Broadcasting before a successful
		// local apply let the fleet advance past the producer when the local
		// write failed (e.g. an immudb ExecAll timeout): the sequencer fell
		// behind its own chain and would build the next block on a stale parent,
		// diverging its state from the fleet. Withholding the block from peers on
		// local failure keeps producer and fleet consistent — the round is simply
		// retried at the same height.
		consensus.markRoundStep(metrics.StepApplyStart)
		if err := messaging.ProcessBlockLocally(block, blsResults); err != nil {
			consensus.finishRound(ctx, metrics.OutcomeFailed, metrics.ReasonApplyFailed)
			Alerts.NewAlertBuilder(alert_ctx).
				AlertName(helper.Alert_Consensus_ProcessBlockFailed_FailedToProcessBlockLocally).
				Status(Alerts.AlertStatusError).
				Severity(Alerts.SeverityError).
				Description("Failed to process block locally — block withheld from peers (not broadcast)").
				Msg(err.Error()).
				Label("block_number", fmt.Sprintf("%d", block.BlockNumber)).
				Label("block_hash", block.BlockHash.Hex()).
				Send()
			// The certified block was never committed, so the retry at this
			// height is a new round (R3). ProcessBlockLocally has already
			// released the height's proposal claim.
			// The orchestrator marked these transactions included when it
			// submitted the block; tell it they did not land, as for a
			// rejected round.
			// At a locked height the certified block will be proposed again;
			// its report waits until the height commits (see above).
			if lockedBlockMayCommit(block) {
				detail := ""
				if err != nil {
					detail = err.Error()
				}
				deferLockedReport(block, localApplyFailureReason, detail)
			} else {
				reportLocalApplyFailure(block, err)
			}
			if later := consensus.advancePeriodAfterFailedRound(ctx, block.BlockNumber, "local apply failed"); later != nil {
				// ProcessBlockLocally released the height's claim. Take it back
				// for the timeout round, so no proposal at the old period starts
				// while it runs (as on the rejected-round path below).
				height := block.BlockNumber
				if proposalguard.Default.Claim(height) {
					afterUnlock = append(afterUnlock, later, func() { proposalguard.Default.Release(height) })
				} else {
					afterUnlock = append(afterUnlock, later)
				}
			}
			return fmt.Errorf("failed to process block locally; withheld from peers: %w", err)
		}

		// Locking state for this committed height is pruned by the
		// RegisterHeightCommittedHook in locking_rounds.go, which fires from
		// messaging.NoteHeightCommitted inside ProcessBlockLocally above — so the
		// sync and failover commit paths are cleaned up too, not only this one.
		// (#6)

		consensus.markRoundStep(metrics.StepApplyEnd)

		// Local apply succeeded → propagate to peers. A broadcast failure here is
		// NOT fatal: the block is already committed and finalized on the producer,
		// and peers reconcile via gossip / sync catch-up. This is the safe
		// direction (producer ahead, fleet catches up), unlike the old order that
		// could leave the producer behind.
		if err := messaging.BroadcastBlockToEveryNodeWithExtraData(consensus.Host, block, consensusReached, extraData, blsResults); err != nil {
			logger().Warn(ctx, "Block applied locally but broadcast to peers failed; peers will reconcile via catch-up",
				ion.String("error", err.Error()),
				ion.String("block_hash", block.BlockHash.Hex()),
				ion.Int64("block_number", int64(block.BlockNumber)),
				ion.String("function", "Consensus.BroadcastAndProcessBlock"))
		}

		consensus.markRoundStep(metrics.StepBroadcastEnd)
		consensus.finishRound(ctx, metrics.OutcomeCertified, metrics.ReasonNone)

		logger().Info(ctx, "Applied block locally and broadcast to peers",
			ion.Int("bls_results", len(blsResults)),
			ion.String("block_hash", block.BlockHash.Hex()),
			ion.Int64("block_number", int64(block.BlockNumber)),
			ion.String("function", "Consensus.BroadcastAndProcessBlock"))

		Alerts.NewAlertBuilder(alert_ctx).
			AlertName(helper.Alert_Consensus_ProcessBlockSuccess_BlockProcessedLocally).
			Status(Alerts.AlertStatusSuccess).
			Severity(Alerts.SeveritySuccess).
			Description("Block processed locally - account balances updated").
			Label("block_number", fmt.Sprintf("%d", block.BlockNumber)).
			Label("block_hash", block.BlockHash.Hex()).
			Send()
	} else {
		// Consensus not reached is a valid BFT outcome, not an infrastructure error.
		// Broadcast the "rejected" status so nodes discard the block; it is never
		// applied locally. The alert from VerifyConsensusWithBLS already notifies
		// about the failed vote, so a broadcast error here is not propagated.

		if err := messaging.BroadcastBlockToEveryNodeWithExtraData(consensus.Host, block, consensusReached, extraData, blsResults); err != nil {
			logger().Warn(ctx, "Failed to broadcast rejected-block notice to peers",
				ion.String("error", err.Error()),
				ion.String("block_hash", block.BlockHash.Hex()),
				ion.Int64("block_number", int64(block.BlockNumber)),
				ion.String("function", "Consensus.BroadcastAndProcessBlock"))
		}
		consensus.markRoundStep(metrics.StepBroadcastEnd)
		consensus.finishRound(ctx, metrics.OutcomeFailed, consensus.failReasonOr(metrics.ReasonNoQuorum))

		logger().Info(ctx, "Broadcasted rejected block",
			ion.Int("bls_results", len(blsResults)),
			ion.String("block_hash", block.BlockHash.Hex()),
			ion.Int64("block_number", int64(block.BlockNumber)),
			ion.String("function", "Consensus.BroadcastAndProcessBlock"))

		reason, detail := consensus.takeRejectSummary()
		if reason == "" {
			reason = "consensus not reached (no reason captured)"
		}
		// Consensus failure halts block production — this is an ERROR, not a
		// warning. Keep the Description a short headline and put the specifics in
		// labels (no Description+Msg concatenation, no duplicated reason).
		ab := Alerts.NewAlertBuilder(alert_ctx).
			AlertName(helper.Alert_Consensus_BlockRejectedByConsensus).
			Status(Alerts.AlertStatusError).
			Severity(Alerts.SeverityError).
			Description("Consensus failed — block rejected (quorum not reached)").
			Label("block_number", fmt.Sprintf("%d", block.BlockNumber)).
			Label("block_hash", block.BlockHash.Hex()).
			Label("bls_results", fmt.Sprintf("%d", len(blsResults))).
			Label("reason", reason)
		if detail != "" {
			ab = ab.Label("buddy_rejections", detail)
		}
		ab.Send()

		// Tell the orchestrator its transactions did NOT land. It marked them
		// "included" the moment /api/process-block returned, which happens
		// before any vote is requested — so without this report a rejected
		// block's transactions stay mislabelled as included in its
		// failed-transaction table.
		//
		// Safe to call under consensus.mu: the payload is snapshotted
		// synchronously and delivered on a background sender. Disabled (no-op)
		// unless orchestrator.url + orchestrator.api_key are configured, and it
		// can never block or fail this round.
		// At a locked height a block with a prepare certificate may still be
		// certified at a later period: its report waits until the height
		// commits, and is sent only if another block committed there.
		if lockedBlockMayCommit(block) {
			deferLockedReport(block, reason, detail)
		} else {
			RejectionReport.Send(block, reason, detail)
		}

		// R3: the retry at this height is a new round. Advance the period
		// first, then free the height's proposal claim - the consensus
		// terminal that normally releases it (ProcessBlockLocally) never runs
		// on this path, so without this a resubmission would be refused as
		// height_in_flight until the claim's TTL expires.
		if later := consensus.advancePeriodAfterFailedRound(ctx, block.BlockNumber, reason); later != nil {
			// Free the height only after the timeout round has moved its
			// period, so a resubmission is stamped with the new one.
			height := block.BlockNumber
			afterUnlock = append(afterUnlock, later, func() { proposalguard.Default.Release(height) })
		} else {
			proposalguard.Default.Release(block.BlockNumber)
		}
	}

	return nil
}

// advancePeriodAfterFailedRound moves height to its next period (R3) after a
// round ended without the block being committed, so the next proposal at the
// height is a new round: buddies may sign it (they sign one block per round),
// and under committee v2 with a pool larger than the committee it seats a
// different committee. Buddy refusals collected during the round
// (parseVoteResultResponse) lift the period above rounds this process does
// not remember, e.g. after a restart.
//
// At a locked height it returns the timeout round, to run once consensus.mu is
// released; otherwise nil.
func (consensus *Consensus) advancePeriodAfterFailedRound(ctx context.Context, height uint64, reason string) func() {
	if messaging.LockingActive(height) {
		// The next period needs this period's timeout certificate.
		return consensus.lockingAdvanceLater(ctx, height, reason)
	}
	next, capped := messaging.DefaultProposerPeriods.AdvanceAfterFailure(height, config.MaxMainPeers)
	if capped {
		logger().Error(ctx, "Height reached the period cap; it cannot commit without operator attention",
			fmt.Errorf("period cap %d reached at height %d", config.MaxPeriodAt(height), height),
			ion.Uint64("block_number", height),
			ion.Uint64("period", next),
			ion.String("reason", reason),
			ion.String("function", "Consensus.advancePeriodAfterFailedRound"))
		Alerts.NewAlertBuilder(ctx).
			AlertName("Consensus: Period Cap Reached").
			Status(Alerts.AlertStatusError).
			Severity(Alerts.SeverityError).
			Description(fmt.Sprintf("Height %d failed %d rounds and reached the period cap; it cannot commit until the cause is fixed", height, config.MaxPeriodAt(height))).
			Label("block_number", fmt.Sprintf("%d", height)).
			Label("reason", reason).
			Send()
		return nil
	}
	logger().Info(ctx, "Round failed; next proposal at this height uses a new period",
		ion.Uint64("block_number", height),
		ion.Uint64("next_period", next),
		ion.String("reason", reason),
		ion.String("function", "Consensus.advancePeriodAfterFailedRound"))
	return nil
}

// CleanupSubscriptions unsubscribes from consensus-related topics to prevent resource leaks
// This should be called after each consensus round completes (success or failure)
func (consensus *Consensus) CleanupSubscriptions(ctx context.Context) {
	if consensus.gossipnode == nil {
		return
	}

	gps := consensus.gossipnode.GetGossipPubSub()
	if gps == nil {
		return
	}

	// Unsubscribe from consensus channel
	if err := Subscription.Unsubscribe(gps, config.PubSub_ConsensusChannel); err != nil {
		logger().Warn(ctx, "Failed to unsubscribe from consensus channel",
			ion.String("error", err.Error()),
			ion.String("function", "Consensus.CleanupSubscriptions"))
	} else {
		logger().Info(ctx, "Cleaned up consensus channel subscription",
			ion.String("function", "Consensus.CleanupSubscriptions"))
	}

	// Unsubscribe from CRDT sync channel
	if err := Subscription.Unsubscribe(gps, config.Pubsub_CRDTSync); err != nil {
		// This may fail if we never subscribed - that's OK
		logger().Debug(ctx, "Failed to unsubscribe from CRDT sync channel (may not have been subscribed)",
			ion.String("error", err.Error()),
			ion.String("function", "Consensus.CleanupSubscriptions"))
	}
}

// sendRejectionReport is RejectionReport.Send; a seam for tests.
var sendRejectionReport = RejectionReport.Send

// localApplyFailureReason is the reason reported to the orchestrator when a
// certified block could not be applied or stored on the sequencer.
const localApplyFailureReason = "certified, but the sequencer could not apply or store it; block withheld"

// reportLocalApplyFailure reports a certified block that the sequencer could
// not apply or store. The block is withheld from peers, so its transactions
// did not land.
func reportLocalApplyFailure(block *config.ZKBlock, err error) {
	detail := ""
	if err != nil {
		detail = err.Error()
	}
	sendRejectionReport(block, localApplyFailureReason, detail)
}
