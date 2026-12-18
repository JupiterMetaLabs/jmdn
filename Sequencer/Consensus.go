package Sequencer

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"gossipnode/AVC/BuddyNodes/MessagePassing"
	BLS_Signer "gossipnode/AVC/BuddyNodes/MessagePassing/BLS_Signer"
	BLS_Verifier "gossipnode/AVC/BuddyNodes/MessagePassing/BLS_Verifier"
	"gossipnode/AVC/BuddyNodes/MessagePassing/Service"
	MessagePassingStructs "gossipnode/AVC/BuddyNodes/MessagePassing/Structs"
	"gossipnode/Pubsub"
	"gossipnode/Sequencer/Alerts"
	"gossipnode/Sequencer/Triggers/Maps"
	"gossipnode/Sequencer/common"
	"gossipnode/Sequencer/helper"
	"gossipnode/config"
	GRO "gossipnode/config/GRO"
	PubSubMessages "gossipnode/config/PubSubMessages"
	"gossipnode/config/settings"
	"gossipnode/explorer/lifecycle"
	"gossipnode/internal/reputation"
	"gossipnode/internal/streamread"
	"gossipnode/messaging"
	"gossipnode/messaging/BlockProcessing"
	"gossipnode/metrics"
	"gossipnode/pkg/diskguard"
	"gossipnode/seednode"

	"github.com/JupiterMetaLabs/goroutine-orchestrator/manager/local"
	"github.com/JupiterMetaLabs/ion"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/multiformats/go-multiaddr"
	"go.opentelemetry.io/otel/attribute"
)

// startDiskCheck is the disk guard Start consults before proposing (a seam
// for tests).
var startDiskCheck = diskguard.Check

// ConnectedNessCheck checks connectedness of candidates and returns connected peers
// It stops checking once it has found enough peers (maxPeers), or after checking all candidates
func (consensus *Consensus) ConnectedNessCheck(candidates []PubSubMessages.Buddy_PeerMultiaddr, maxPeers int) (map[peer.ID]multiaddr.Multiaddr, error) {
	logger_ctx := context.Background()
	tracer := logger().Tracer("Consensus")
	trace_ctx, span := tracer.Start(logger_ctx, "Consensus.ConnectedNessCheck")
	defer span.End()

	startTime := time.Now().UTC()
	span.SetAttributes(
		attribute.Int("max_peers", maxPeers),
		attribute.Int("candidates_count", len(candidates)),
	)

	logger().Info(trace_ctx, "Checking connectedness of candidates",
		ion.Int("max_peers", maxPeers),
		ion.Int("candidates_count", len(candidates)),
		ion.String("function", "Consensus.ConnectedNessCheck"))

	if candidates == nil {
		err := fmt.Errorf("CONNECTEDNESSCHECK: candidates are nil")
		span.RecordError(err)
		span.SetAttributes(attribute.String("status", "validation_failed"))
		return nil, err
	}
	if maxPeers <= 0 {
		err := fmt.Errorf("CONNECTEDNESSCHECK: maxPeers must be greater than 0")
		span.RecordError(err)
		span.SetAttributes(attribute.String("status", "validation_failed"))
		return nil, err
	}

	reachablePeers := make(map[peer.ID]multiaddr.Multiaddr, maxPeers)
	for _, candidate := range candidates {
		if len(reachablePeers) >= maxPeers {
			break // We have enough peers
		}
		connectedness := consensus.Host.Network().Connectedness(candidate.PeerID)
		if connectedness == network.Connected {
			reachablePeers[candidate.PeerID] = candidate.Multiaddr
			logger().Info(trace_ctx, "Buddy node is actually connected",
				ion.String("peer_id", candidate.PeerID.String()),
				ion.String("connectedness", connectedness.String()),
				ion.String("function", "Consensus.ConnectedNessCheck"))
		}
	}

	duration := time.Since(startTime).Seconds()
	span.SetAttributes(
		attribute.Int("reachable_peers_count", len(reachablePeers)),
		attribute.Float64("duration", duration),
		attribute.String("status", "success"),
	)
	logger().Info(trace_ctx, "Connectedness check completed",
		ion.Int("reachable_peers", len(reachablePeers)),
		ion.Float64("duration", duration),
		ion.String("function", "Consensus.ConnectedNessCheck"))

	return reachablePeers, nil
}

func (consensus *Consensus) Start(zkblock *config.ZKBlock) (retErr error) {
	// A node whose block apply is halted (BlockProcessing.ErrApplyHalted)
	// cannot apply what it would propose: a round would only have the
	// committee certify a block this node then withholds. Refuse until the
	// node is resynced and the halt cleared.
	if reason, herr := BlockProcessing.ApplyHaltReason(); herr != nil {
		return fmt.Errorf("CONSENSUSERROR.HALTED: cannot read the block-apply halt record, not proposing: %w", herr)
	} else if reason != "" {
		return fmt.Errorf("CONSENSUSERROR.HALTED: not proposing (%s): %w", reason, BlockProcessing.ErrApplyHalted)
	}
	// A store that latched as diverged accepts no writes, so this node could
	// not apply what it proposes: halt (recorded) and refuse.
	if serr := BlockProcessing.HaltIfStoreDiverged(context.Background()); serr != nil {
		return fmt.Errorf("CONSENSUSERROR.HALTED: not proposing: %w", serr)
	}
	// Disk guard: with a data volume nearly full this node would refuse to
	// apply the block (BlockProcessing's guard), so a round would only have
	// the committee certify a block it then withholds, once per period for as
	// long as the disk stays low. Refuse to propose instead; the guard in the
	// apply path stays as the backstop. Retryable: the next submission
	// proposes again once space is freed.
	if derr := startDiskCheck(); derr != nil {
		return fmt.Errorf("CONSENSUSERROR.DISKLOW: not proposing: %w", derr)
	}

	// Committee locking rule: a proposal above period 0 needs the timeout
	// certificate of the period before, and must be the block it names, if
	// it names one. Members refuse anything else; refuse it here first.
	if messaging.LockingActive(zkblock.BlockNumber) {
		if _, err := lockingJustification(zkblock); err != nil {
			return fmt.Errorf("CONSENSUSERROR.LOCKING: not proposing: %w", err)
		}
	}

	// Round timing (W1): from here on this is a round. If Start fails before
	// handing off to the async flow, the round ends here as setup_failed.
	consensus.beginRoundTiming(zkblock)
	// W2: this round's committee size (k(p) from the growth height, else 7).
	setRoundCommitteeSize(zkblock)
	defer func() {
		if retErr != nil {
			consensus.finishRound(context.Background(), metrics.OutcomeFailed, metrics.ReasonSetupFailed)
		}
	}()

	// Create root context for the entire consensus process
	rootCtx := context.Background()
	tracer := logger().Tracer("Consensus")
	trace_ctx, rootSpan := tracer.Start(rootCtx, "Consensus.Start")
	// NOTE: We do NOT defer rootSpan.End() here because the goroutine needs to end it
	// when it completes. The root span will be ended in startEventDrivenFlowAfterSubscriptionPermission

	startTime := time.Now().UTC()
	rootSpan.SetAttributes(
		attribute.Int64("block_number", int64(zkblock.BlockNumber)),
		attribute.String("block_hash", zkblock.BlockHash.Hex()),
		attribute.Int("tx_count", len(zkblock.Transactions)),
	)

	logger().Info(trace_ctx, "Starting consensus process",
		ion.Int64("block_number", int64(zkblock.BlockNumber)),
		ion.String("block_hash", zkblock.BlockHash.Hex()),
		ion.Int("tx_count", len(zkblock.Transactions)),
		ion.String("function", "Consensus.Start"))

	if common.LocalGRO == nil {
		var err error
		common.LocalGRO, err = common.InitializeGRO(GRO.SequencerConsensusLocal)
		if err != nil {
			rootSpan.RecordError(err)
			rootSpan.SetAttributes(attribute.String("status", "gro_init_failed"))
			logger().Error(trace_ctx, "Failed to initialize local gro",
				err,
				ion.String("function", "Consensus.Start"))
			return fmt.Errorf("CONSENSUSERROR.START: failed to initialize local gro: %v", err)
		}
		rootSpan.SetAttributes(attribute.Bool("gro_initialized", true))
	}

	// Context for the alerts - will be cancelled when Start() returns
	alert_ctx, alert_cancel := context.WithCancel(trace_ctx)
	defer alert_cancel()

	// Create logger_ctx for synchronous operations in Start()
	// This is used for synchronous operations that complete before Start() returns
	logger_ctx := trace_ctx

	// Warmup the consensus
	warmupCtx, warmupSpan := tracer.Start(trace_ctx, "Consensus.Start.warmup")
	warmupStartTime := time.Now().UTC()
	logger().Info(warmupCtx, "Starting consensus warmup",
		ion.String("function", "Consensus.Start.warmup"))

	candidates, errMSG := consensus.warmup(warmupCtx)
	if errMSG != nil {
		warmupSpan.RecordError(errMSG)
		warmupSpan.SetAttributes(attribute.String("status", "failed"))
		warmupDuration := time.Since(warmupStartTime).Seconds()
		warmupSpan.SetAttributes(attribute.Float64("duration", warmupDuration))
		logger().Error(warmupCtx, "Failed to warmup consensus",
			errMSG,
			ion.Float64("duration", warmupDuration),
			ion.String("function", "Consensus.Start.warmup"))
		warmupSpan.End()
		return fmt.Errorf("CONSENSUSERROR.WARMUP: failed to warmup consensus: %v", errMSG)
	}
	warmupDuration := time.Since(warmupStartTime).Seconds()
	warmupSpan.SetAttributes(
		attribute.Int("candidates_count", len(candidates)),
		attribute.Float64("duration", warmupDuration),
		attribute.String("status", "success"),
	)
	logger().Info(warmupCtx, "Consensus warmup completed",
		ion.Int("candidates_count", len(candidates)),
		ion.Float64("duration", warmupDuration),
		ion.String("function", "Consensus.Start.warmup"))
	warmupSpan.End()

	// (Committee-source) When the seed authority key is pinned, votes are
	// authorized against the seed-signed committee snapshot (keyAuthorized →
	// eligibleMembers). Selection MUST draw from that SAME eligible set, or a peer
	// that is keyed live but absent from the epoch-frozen / blocklist- and cap-
	// trimmed authorized set gets selected and then rejected as "unauthorized",
	// silently dropping quorum (observed halt). Filtering here makes selection ⊆
	// authorization: the sequencer only picks signed, authorized peers. FAIL
	// CLOSED — if the eligible set is unavailable while pinned, abort the round
	// rather than select unsigned peers. Unpinned (legacy) selection is unchanged.
	//
	// pinnedEligible keeps that same set for the seat-resolution step below, so a
	// seat is only ever added to the pool if it is also in the signed set.
	var pinnedEligible map[string]struct{}
	if settings.IsLoaded() && strings.TrimSpace(settings.Get().Consensus.SeedAuthorityBLSPub) != "" {
		// WarmupPeerIDsForEpoch, not EligibleCommitteePeerIDs: under
		// JMDN_COMMITTEE_V2 the seated committee rotates across the WHOLE
		// uncapped pool every height, so the sequencer must be connected to
		// all of it, not to the capped prefix it used to seat. With the flag
		// off this returns the capped set exactly as before.
		//
		// F-7: pinned to THIS round's SelectionPeriod (the same clock
		// fleetCommitteeSnapshotFor draws the seated committee from), not the old
		// unconditionally-live WarmupPeerIDs() - see that function's doc
		// comment for why the two must never diverge once
		// consensus.require_pinned_committee is on.
		eligible, eligErr := messaging.WarmupPeerIDsForEpoch(
			messaging.SelectionPeriod(messaging.EpochForHeight(zkblock.BlockNumber)))
		if eligErr != nil {
			return fmt.Errorf("CONSENSUSERROR.WARMUP: pinned committee eligibility unavailable (fail-closed): %w", eligErr)
		}
		kept := make([]PubSubMessages.Buddy_PeerMultiaddr, 0, len(candidates))
		for _, cand := range candidates {
			if _, ok := eligible[cand.PeerID.String()]; ok {
				kept = append(kept, cand)
			}
		}
		logger().Info(trace_ctx, "Committee-source: filtered buddy candidates to pinned eligible (signed) set",
			ion.Int("candidates_before", len(candidates)),
			ion.Int("candidates_after", len(kept)),
			ion.Int("eligible_set_size", len(eligible)),
			ion.String("function", "Consensus.Start.committeeFilter"))
		candidates = kept
		pinnedEligible = eligible
	}

	// (Seat-order) The filter above deliberately keeps the WHOLE eligible pool,
	// because under JMDN_COMMITTEE_V2 the seated committee rotates across all of
	// it. Everything below truncates, though: ConnectedNessCheck stops at
	// maxPeersToCheck and the Step-3 split takes the first MaxMainPeers connected
	// candidates as MainPeers. With a pool larger than those caps, and the probe
	// list built by ranging over a map, the sequencer could dial and ask for
	// votes from peers that are NOT seated this round while omitting peers that
	// are — the votes then fail authorization at tally time and the round loses
	// quorum with no selection error anywhere in the logs.
	//
	// So order the pool by seat before anything truncates it. Ordering only: no
	// candidate is dropped or duplicated (see Sequencer/committee_seating.go).
	// FAIL CLOSED — under v2 an unorderable pool means the truncation is back to
	// arbitrary, which is the silent-halt case; abort the round loudly instead.
	// With JMDN_COMMITTEE_V2 off this block does not run and behaviour is
	// unchanged.
	seatOrdered := false
	if messaging.CommitteeV2Enabled && len(candidates) > 0 {
		if zkblock == nil {
			return fmt.Errorf("CONSENSUSERROR.SEATORDER: nil block, cannot derive the round context (fail-closed)")
		}
		roundCtx := messaging.RoundContextForBlock(zkblock)
		seated, selErr := messaging.SelectCommittee(roundCtx)
		if selErr != nil {
			return fmt.Errorf("CONSENSUSERROR.SEATORDER: committee selection failed (fail-closed): %w", selErr)
		}
		// Selection is global and self-inclusive; only dialling excludes self.
		dialTargets := messaging.DialTargetsForRound(seated, consensus.Host.ID().String())

		// (Seat-resolve) The pool above is NodeSelection's reputation-filtered
		// list; the seats are not reputation-filtered. A seat the weight band
		// dropped has no multiaddr here and could never be asked to vote, while
		// it still counts toward n - the missing_seats:7 / dialable:0 halt. Look
		// such seats up in the seed's ListBuddy address book and add them, so
		// every seat is dialled. Best-effort: on a seed error nothing is added
		// and the round proceeds as before. See committee_seat_resolve.go.
		if len(MissingSeatIDs(candidates, dialTargets)) > 0 {
			bookCtx, bookCancel := context.WithTimeout(trace_ctx, 3*time.Second)
			book, bookErr := seatAddressBook(bookCtx)
			bookCancel()
			if bookErr != nil {
				logger().Warn(trace_ctx, "Committee-source: seat address book unavailable; missing seats stay undialled",
					ion.Int64("block_number", int64(zkblock.BlockNumber)),
					ion.String("error", bookErr.Error()),
					ion.String("function", "Consensus.Start.seatResolve"))
			} else {
				var res SeatResolution
				candidates, res = ResolveMissingSeats(candidates, dialTargets, book, pinnedEligible)
				logger().Info(trace_ctx, "Committee-source: resolved seated peers missing from the candidate pool",
					ion.Int64("block_number", int64(zkblock.BlockNumber)),
					ion.Int("address_book_size", len(book)),
					ion.Int("added", len(res.Added)),
					ion.String("added_peer_ids", strings.Join(res.Added, ",")),
					ion.Int("no_address", len(res.NoAddress)),
					ion.String("no_address_peer_ids", strings.Join(res.NoAddress, ",")),
					ion.Int("unauthorized", len(res.Unauthorized)),
					ion.String("unauthorized_peer_ids", strings.Join(res.Unauthorized, ",")),
					ion.String("function", "Consensus.Start.seatResolve"))
			}
		}

		ordered, missingSeats := OrderCandidatesBySeat(candidates, dialTargets)
		candidates = ordered
		seatOrdered = true

		logger().Info(trace_ctx, "Committee-source: ordered buddy candidates by seat",
			ion.Int64("block_number", int64(zkblock.BlockNumber)),
			ion.Int("candidates", len(candidates)),
			ion.Int("seated", len(seated)),
			ion.Int("dial_targets", len(dialTargets)),
			ion.Int("missing_seats", len(missingSeats)),
			ion.String("function", "Consensus.Start.seatOrder"))
		if len(missingSeats) > 0 {
			// Not fatal on its own: quorum can still be met by the seats that ARE
			// in the pool. It is the thing to look at first when it is not.
			logger().Warn(trace_ctx, "Committee-source: seated peers absent from the candidate pool",
				ion.Int64("block_number", int64(zkblock.BlockNumber)),
				ion.Int("missing_seats", len(missingSeats)),
				ion.String("missing_peer_ids", strings.Join(missingSeats, ",")),
				ion.String("function", "Consensus.Start.seatOrder"))
		}
	}

	// Connect to the candidates first via AddPeerCache
	addPeersCtx, addPeersSpan := tracer.Start(trace_ctx, "Consensus.Start.addPeersToCache")
	addPeersStartTime := time.Now().UTC()
	logger().Info(addPeersCtx, "Adding peers to cache",
		ion.Int("candidates_count", len(candidates)),
		ion.String("function", "Consensus.Start.addPeersToCache"))

	stats := helper.AddBuddyNodesTemporarily(candidates)
	if stats.GetReachablePeers() == nil {
		err := fmt.Errorf("CONSENSUSERROR.ADDPEERSCACHE: failed to add peers to cache: %v", stats.GetUnreachablePeers())
		addPeersSpan.RecordError(err)
		addPeersSpan.SetAttributes(attribute.String("status", "failed"))
		addPeersDuration := time.Since(addPeersStartTime).Seconds()
		addPeersSpan.SetAttributes(attribute.Float64("duration", addPeersDuration))
		logger().Error(addPeersCtx, "Failed to add peers to cache",
			err,
			ion.Float64("duration", addPeersDuration),
			ion.String("function", "Consensus.Start.addPeersToCache"))
		addPeersSpan.End()
		return err
	}

	addPeersDuration := time.Since(addPeersStartTime).Seconds()
	addPeersSpan.SetAttributes(
		attribute.Int("reachable_peers_count", len(stats.GetReachablePeers())),
		attribute.Int("unreachable_peers_count", len(stats.GetUnreachablePeers())),
		attribute.Int("total_peers", stats.GetTotalPeers()),
		attribute.Float64("duration", addPeersDuration),
		attribute.String("status", "success"),
	)
	logger().Info(addPeersCtx, "Peers added to cache",
		ion.Int("reachable_peers", len(stats.GetReachablePeers())),
		ion.Int("unreachable_peers", len(stats.GetUnreachablePeers())),
		ion.Int("total_peers", stats.GetTotalPeers()),
		ion.Float64("time_taken_seconds", stats.GetTimeTaken().Seconds()),
		ion.Float64("duration", addPeersDuration),
		ion.String("function", "Consensus.Start.addPeersToCache"))
	addPeersSpan.End()

	// Now connect to final buddy nodes - ONLY main candidates first, backup only if needed
	connectednessCtx, connectednessSpan := tracer.Start(trace_ctx, "Consensus.Start.verifyConnectedness")
	connectednessStartTime := time.Now().UTC()
	maxPeersToCheck := committeeSize() + config.MaxBackupPeers

	// ConvertMapToSlice ranges over a map, so the order it hands to
	// ConnectedNessCheck — which TRUNCATES at maxPeersToCheck — is randomized per
	// call. When the pool was seat-ordered above, keep that order across the
	// map instead, so the cut falls on unseated tail candidates rather than on an
	// arbitrary subset of the committee. The probe cap is then raised to the full
	// probe list: under v2 the seated committee rotates over the whole uncapped
	// pool, so the sequencer wants every reachable pool member accounted for. The
	// Step-3 split below still caps MainPeers at config.MaxMainPeers — the extra
	// peers land in backup, which is where the pool tail belongs.
	probeOrder := helper.ConvertMapToSlice(stats.GetReachablePeers())
	if seatOrdered {
		probeOrder = ReachableInCandidateOrder(candidates, stats.GetReachablePeers())
		if len(probeOrder) > maxPeersToCheck {
			maxPeersToCheck = len(probeOrder)
		}
	}

	logger().Info(connectednessCtx, "Verifying connectedness of peers",
		ion.Int("max_peers_to_check", maxPeersToCheck),
		ion.Int("probe_list", len(probeOrder)),
		ion.Bool("seat_ordered", seatOrdered),
		ion.String("function", "Consensus.Start.verifyConnectedness"))

	reachablePeers, errMSG := consensus.ConnectedNessCheck(
		probeOrder,
		maxPeersToCheck,
	)
	if errMSG != nil {
		connectednessSpan.RecordError(errMSG)
		connectednessSpan.SetAttributes(attribute.String("status", "failed"))
		connectednessDuration := time.Since(connectednessStartTime).Seconds()
		connectednessSpan.SetAttributes(attribute.Float64("duration", connectednessDuration))
		logger().Error(connectednessCtx, "Failed to verify connectedness",
			errMSG,
			ion.Float64("duration", connectednessDuration),
			ion.String("function", "Consensus.Start.verifyConnectedness"))
		connectednessSpan.End()
		return fmt.Errorf("CONSENSUSERROR.CONNECTEDNESSCHECK: failed to verify connectedness: %v", errMSG)
	}

	connectednessDuration := time.Since(connectednessStartTime).Seconds()
	connectednessSpan.SetAttributes(
		attribute.Int("connected_peers_count", len(reachablePeers)),
		attribute.Int("candidates_count", len(candidates)),
		attribute.Float64("duration", connectednessDuration),
		attribute.String("status", "success"),
	)
	logger().Info(connectednessCtx, "Verified connected peers",
		ion.Int("connected_peers", len(reachablePeers)),
		ion.Int("candidates", len(candidates)),
		ion.Float64("duration", connectednessDuration),
		ion.String("function", "Consensus.Start.verifyConnectedness"))
	connectednessSpan.End()

	// Step 3: Split into Main and Backup based on first MaxMainPeers connected peers
	splitCtx, splitSpan := tracer.Start(trace_ctx, "Consensus.Start.splitCandidates")
	splitStartTime := time.Now().UTC()
	logger().Info(splitCtx, "Splitting candidates into main and backup",
		ion.String("function", "Consensus.Start.splitCandidates"))

	MainCandidates, BackupCandidates := helper.InitCandidateLists(len(candidates))
	mainCount := 0

	// Iterate through original candidates to preserve order, but only include connected ones
	for _, candidate := range candidates {
		if _, isConnected := reachablePeers[candidate.PeerID]; isConnected {
			if mainCount < committeeSize() {
				MainCandidates = append(MainCandidates, candidate)
				mainCount++
			} else {
				BackupCandidates = append(BackupCandidates, candidate)
			}
		}
	}

	// FORM AT QUORUM, NOT AT FULL STRENGTH. Voting needs ByzantineQuorum(n); demanding
	// all n here made one absent member halt the chain (see Sequencer/committee_quorum.go).
	requiredPeers := requiredMainPeers()
	if len(MainCandidates) < requiredPeers {
		ErrorMessage := fmt.Sprintf("CONSENSUSERROR.POPULATEPEERLIST: insufficient actually connected peers: got %d, need at least %d (BFT quorum; committee cap %d). Connected: %d, Unreachable: %d",
			len(MainCandidates), requiredPeers, committeeSize(), len(reachablePeers), len(stats.GetUnreachablePeers()))

		splitSpan.RecordError(fmt.Errorf("%s", ErrorMessage))
		splitSpan.SetAttributes(
			attribute.String("status", "insufficient_peers"),
			attribute.Int("main_candidates", len(MainCandidates)),
			attribute.Int("required", committeeSize()),
		)
		splitDuration := time.Since(splitStartTime).Seconds()
		splitSpan.SetAttributes(attribute.Float64("duration", splitDuration))
		logger().Error(splitCtx, "Insufficient connected peers",
			fmt.Errorf("%s", ErrorMessage),
			ion.Int("main_candidates", len(MainCandidates)),
			ion.Int("required", committeeSize()),
			ion.Int("connected", len(reachablePeers)),
			ion.Int("unreachable", len(stats.GetUnreachablePeers())),
			ion.String("function", "Consensus.Start.splitCandidates"))
		splitSpan.End()

		Alerts.NewAlertBuilder(alert_ctx).
			AlertName(helper.Alert_Consensus_InsufficientPeers).
			Status(Alerts.AlertStatusError).
			Severity(Alerts.SeverityError).
			Description(ErrorMessage).
			Send()

		return fmt.Errorf("%s", ErrorMessage)
	}

	splitDuration := time.Since(splitStartTime).Seconds()
	splitSpan.SetAttributes(
		attribute.Int("main_candidates_count", len(MainCandidates)),
		attribute.Int("backup_candidates_count", len(BackupCandidates)),
		attribute.Float64("duration", splitDuration),
		attribute.String("status", "success"),
	)
	logger().Info(splitCtx, "Split candidates into main and backup",
		ion.Int("main_candidates", len(MainCandidates)),
		ion.Int("backup_candidates", len(BackupCandidates)),
		ion.Float64("duration", splitDuration),
		ion.String("function", "Consensus.Start.splitCandidates"))
	splitSpan.End()

	// Populate consensus.PeerList directly from MainCandidates and BackupCandidates
	populateCtx, populateSpan := tracer.Start(trace_ctx, "Consensus.Start.populatePeerList")
	populateStartTime := time.Now().UTC()
	logger().Info(populateCtx, "Populating peer list",
		ion.Int("main_candidates", len(MainCandidates)),
		ion.Int("backup_candidates", len(BackupCandidates)),
		ion.String("function", "Consensus.Start.populatePeerList"))

	errMSG = consensus.PopulatePeerList(MainCandidates, BackupCandidates)
	if errMSG != nil {
		populateSpan.RecordError(errMSG)
		populateSpan.SetAttributes(attribute.String("status", "failed"))
		populateDuration := time.Since(populateStartTime).Seconds()
		populateSpan.SetAttributes(attribute.Float64("duration", populateDuration))
		ErrorMessage := fmt.Sprintf("CONSENSUSERROR.POPULATEPEERLIST: failed to populate peer list: %v", errMSG)
		logger().Error(populateCtx, "Failed to populate peer list",
			errMSG,
			ion.Float64("duration", populateDuration),
			ion.String("function", "Consensus.Start.populatePeerList"))
		populateSpan.End()

		Alerts.NewAlertBuilder(alert_ctx).
			AlertName(helper.Alert_Consensus_FailedToPopulatePeerList).
			Status(Alerts.AlertStatusError).
			Severity(Alerts.SeverityError).
			Description(ErrorMessage).
			Send()
		return fmt.Errorf("%s", ErrorMessage)
	}

	populateDuration := time.Since(populateStartTime).Seconds()
	populateSpan.SetAttributes(
		attribute.Int("main_peers_count", len(consensus.PeerList.MainPeers)),
		attribute.Int("backup_peers_count", len(consensus.PeerList.BackupPeers)),
		attribute.Float64("duration", populateDuration),
		attribute.String("status", "success"),
	)
	logger().Info(populateCtx, "Peer list populated",
		ion.Int("main_peers", len(consensus.PeerList.MainPeers)),
		ion.Int("backup_peers", len(consensus.PeerList.BackupPeers)),
		ion.Float64("duration", populateDuration),
		ion.String("function", "Consensus.Start.populatePeerList"))
	populateSpan.End()

	// Best-effort: annotate each buddy with its latest reported block head from
	// the seednode (populated by ReportBlockState). This NEVER blocks or fails the
	// round — it is a single short-timeout lookup once per round (not per-peer),
	// and on any error the heights render as "?".
	// Best-effort: annotate each buddy with its latest reported block head from the
	// seednode's signed ListBuddy (authenticated gRPC — reuses the sequencer key
	// registered via SetSequencerSignKey; no HTTP, no extra credentials). NEVER
	// blocks or fails the round — one short-timeout call once per round, and on any
	// error the heights render as "?".
	buddyHeads := map[string]uint64{}
	if reuseRoundSetup() {
		// W3 (reuse_round_setup): the heads only decorate a log line, so fetch
		// them in the background instead of holding the round up to 800 ms.
		logBuddyHeadsInBackground(consensus.PeerList.MainPeers)
	} else if sc, err := seednode.NewClient(settings.Get().Network.SeedNode); err != nil {
		logger().Info(trace_ctx, "buddy head enrichment skipped: seed client init failed (best-effort)",
			ion.String("error", err.Error()),
			ion.String("function", "Consensus.Start.buddyHeads"))
	} else {
		headCtx, headCancel := context.WithTimeout(trace_ctx, 800*time.Millisecond)
		if heads, herr := sc.ListBuddyHeads(headCtx); herr == nil {
			buddyHeads = heads
			logger().Info(trace_ctx, "buddy head enrichment: fetched peer heads via signed ListBuddy",
				ion.Int("peers_returned", len(heads)),
				ion.String("function", "Consensus.Start.buddyHeads"))
		} else {
			logger().Info(trace_ctx, "buddy head enrichment failed (best-effort) — buddies will render '?'",
				ion.String("error", herr.Error()),
				ion.String("function", "Consensus.Start.buddyHeads"))
		}
		headCancel()
		_ = sc.Close()
	}

	// add peer ids (+ latest block) to message
	peerIDs := make([]string, 0, len(consensus.PeerList.MainPeers))
	for _, peerID := range consensus.PeerList.MainPeers {
		if h, ok := buddyHeads[peerID.String()]; ok {
			peerIDs = append(peerIDs, fmt.Sprintf("  - %s (latest block %d)", peerID.String(), h))
		} else {
			peerIDs = append(peerIDs, fmt.Sprintf("  - %s (latest block ?)", peerID.String()))
		}
	}
	msg := fmt.Sprintf("Final buddy nodes: %d MaxMainPeers actually connected peers with peerids:\n%s",
		len(consensus.PeerList.MainPeers), strings.Join(peerIDs, "\n"))

	Alerts.NewAlertBuilder(alert_ctx).
		AlertName(helper.Alert_Consensus_BuiltFinalBuddiesList).
		Status(Alerts.AlertStatusInfo).
		Severity(Alerts.SeverityInfo).
		Description(msg).
		Send()

	logger().Info(trace_ctx, "Final buddy nodes list built",
		ion.Int("main_peers_count", len(consensus.PeerList.MainPeers)),
		ion.String("peer_ids", strings.Join(peerIDs, ", ")),
		ion.String("function", "Consensus.Start"))

	// Create ConsensusMessage with ONLY the final connected buddy nodes
	setZKBlockCtx, setZKBlockSpan := tracer.Start(trace_ctx, "Consensus.Start.setZKBlockData")
	setZKBlockStartTime := time.Now().UTC()
	logger().Info(setZKBlockCtx, "Setting ZKBlock data",
		ion.String("function", "Consensus.Start.setZKBlockData"))

	errMSG = consensus.SetZKBlockData(zkblock, MainCandidates)
	if errMSG != nil {
		setZKBlockSpan.RecordError(errMSG)
		setZKBlockSpan.SetAttributes(attribute.String("status", "failed"))
		setZKBlockDuration := time.Since(setZKBlockStartTime).Seconds()
		setZKBlockSpan.SetAttributes(attribute.Float64("duration", setZKBlockDuration))
		ErrorMessage := fmt.Sprintf("CONSENSUSERROR.SETZKBLOCKDATA: failed to set zkblock data: %v", errMSG)
		logger().Error(setZKBlockCtx, "Failed to set ZKBlock data",
			errMSG,
			ion.Float64("duration", setZKBlockDuration),
			ion.String("function", "Consensus.Start.setZKBlockData"))
		setZKBlockSpan.End()

		Alerts.NewAlertBuilder(alert_ctx).
			AlertName(helper.Alert_Consensus_FailedToSetZKBlockData).
			Status(Alerts.AlertStatusError).
			Severity(Alerts.SeverityError).
			Description(ErrorMessage).
			Send()
		return fmt.Errorf("%s", ErrorMessage)
	}

	setZKBlockDuration := time.Since(setZKBlockStartTime).Seconds()
	setZKBlockSpan.SetAttributes(
		attribute.Float64("duration", setZKBlockDuration),
		attribute.String("status", "success"),
	)
	logger().Info(setZKBlockCtx, "ZKBlock data set successfully",
		ion.Float64("duration", setZKBlockDuration),
		ion.String("function", "Consensus.Start.setZKBlockData"))
	setZKBlockSpan.End()

	// Validate consensus configuration
	validateCtx, validateSpan := tracer.Start(trace_ctx, "Consensus.Start.validateConfiguration")
	validateStartTime := time.Now().UTC()
	logger().Info(validateCtx, "Validating consensus configuration",
		ion.String("function", "Consensus.Start.validateConfiguration"))

	if err := ValidateConsensusConfiguration(consensus); err != nil {
		validateSpan.RecordError(err)
		validateSpan.SetAttributes(attribute.String("status", "validation_failed"))
		validateDuration := time.Since(validateStartTime).Seconds()
		validateSpan.SetAttributes(attribute.Float64("duration", validateDuration))
		ErrorMessage := fmt.Sprintf("CONSENSUSERROR.VALIDATECONSENSUSCONFIGURATION: invalid consensus configuration: %v", err)
		logger().Error(validateCtx, "Invalid consensus configuration",
			err,
			ion.Float64("duration", validateDuration),
			ion.String("function", "Consensus.Start.validateConfiguration"))
		validateSpan.End()

		Alerts.NewAlertBuilder(alert_ctx).
			AlertName(helper.Alert_Consensus_FailedToValidateConsensusConfiguration).
			Status(Alerts.AlertStatusError).
			Severity(Alerts.SeverityError).
			Description(ErrorMessage).
			Send()
		return fmt.Errorf("%s", ErrorMessage)
	}

	validateDuration := time.Since(validateStartTime).Seconds()
	validateSpan.SetAttributes(
		attribute.Float64("duration", validateDuration),
		attribute.String("status", "success"),
	)
	logger().Info(validateCtx, "Consensus configuration validated",
		ion.Float64("duration", validateDuration),
		ion.String("function", "Consensus.Start.validateConfiguration"))
	validateSpan.End()

	// Create allowed peers list (1 creator + MaxMainPeers main peers + backup peers for fallback)
	// Include backup peers so they can subscribe if main peers fail to respond
	allowedPeers := make([]peer.ID, 0, config.MaxMainPeers+config.MaxBackupPeers+1)
	allowedPeers = append(allowedPeers, consensus.Host.ID())
	allowedPeers = append(allowedPeers, consensus.PeerList.MainPeers...)
	allowedPeers = append(allowedPeers, consensus.PeerList.BackupPeers...)

	// Setup pubsub channels
	setupPubsubCtx, setupPubsubSpan := tracer.Start(trace_ctx, "Consensus.Start.setupPubsubChannels")
	setupPubsubStartTime := time.Now().UTC()
	logger().Info(setupPubsubCtx, "Setting up pubsub channels",
		ion.Int("allowed_peers", len(allowedPeers)),
		ion.Int("main_peers", len(consensus.PeerList.MainPeers)),
		ion.Int("backup_peers", len(consensus.PeerList.BackupPeers)),
		ion.String("function", "Consensus.Start.setupPubsubChannels"))

	err := consensus.SetGossipnode(config.PubSub_ConsensusChannel)
	if err != nil {
		setupPubsubSpan.RecordError(err)
		setupPubsubSpan.SetAttributes(attribute.String("status", "set_gossipnode_failed"))
		setupPubsubDuration := time.Since(setupPubsubStartTime).Seconds()
		setupPubsubSpan.SetAttributes(attribute.Float64("duration", setupPubsubDuration))
		ErrorMessage := fmt.Sprintf("CONSENSUSERROR.SETGOSSIPNODE: failed to set gossipnode: %v", err)
		logger().Error(setupPubsubCtx, "Failed to set gossipnode",
			err,
			ion.Float64("duration", setupPubsubDuration),
			ion.String("function", "Consensus.Start.setupPubsubChannels"))
		setupPubsubSpan.End()

		Alerts.NewAlertBuilder(alert_ctx).
			AlertName(helper.Alert_Consensus_FailedToSetGossipnode).
			Status(Alerts.AlertStatusError).
			Severity(Alerts.SeverityError).
			Description(ErrorMessage).
			Send()
		return fmt.Errorf("%s", ErrorMessage)
	}

	if err := Pubsub.CreateChannel(consensus.gossipnode.GetGossipPubSub(), config.PubSub_ConsensusChannel, false, allowedPeers); err != nil {
		if err.Error() != fmt.Sprintf("channel %s already exists", config.PubSub_ConsensusChannel) {
			setupPubsubSpan.RecordError(err)
			setupPubsubSpan.SetAttributes(attribute.String("status", "create_channel_failed"))
			setupPubsubDuration := time.Since(setupPubsubStartTime).Seconds()
			setupPubsubSpan.SetAttributes(attribute.Float64("duration", setupPubsubDuration))
			ErrorMessage := fmt.Sprintf("CONSENSUSERROR.CREATECHANNEL: failed to create pubsub channel: %v", err)
			logger().Error(setupPubsubCtx, "Failed to create pubsub channel",
				err,
				ion.String("channel", config.PubSub_ConsensusChannel),
				ion.Float64("duration", setupPubsubDuration),
				ion.String("function", "Consensus.Start.setupPubsubChannels"))
			setupPubsubSpan.End()

			Alerts.NewAlertBuilder(alert_ctx).
				AlertName(helper.Alert_Consensus_FailedToCreatePubsubChannel).
				Status(Alerts.AlertStatusError).
				Severity(Alerts.SeverityError).
				Description(ErrorMessage).
				Send()
			return fmt.Errorf("%s", ErrorMessage)
		}
		setupPubsubSpan.SetAttributes(attribute.Bool("consensus_channel_already_exists", true))
		logger().Info(setupPubsubCtx, "Consensus pubsub channel already exists, reusing",
			ion.String("channel", config.PubSub_ConsensusChannel),
			ion.String("function", "Consensus.Start.setupPubsubChannels"))
	}

	setupPubsubSpan.SetAttributes(
		attribute.String("consensus_channel", config.PubSub_ConsensusChannel),
		attribute.Bool("consensus_channel_created", true),
	)
	logger().Info(setupPubsubCtx, "Successfully created pubsub channel",
		ion.String("channel", config.PubSub_ConsensusChannel),
		ion.String("function", "Consensus.Start.setupPubsubChannels"))

	// Create the CRDT sync channel ONLY for final buddy nodes (vote aggregators) to synchronize their CRDTs
	if err := Pubsub.CreateChannel(consensus.gossipnode.GetGossipPubSub(), config.Pubsub_CRDTSync, false, allowedPeers); err != nil {
		if err.Error() != fmt.Sprintf("channel %s already exists", config.Pubsub_CRDTSync) {
			setupPubsubSpan.RecordError(err)
			logger().Warn(setupPubsubCtx, "Failed to create CRDT sync channel, continuing anyway",
				ion.Err(err),
				ion.String("channel", config.Pubsub_CRDTSync),
				ion.String("function", "Consensus.Start.setupPubsubChannels"))
		} else {
			setupPubsubSpan.SetAttributes(attribute.Bool("crdt_channel_already_exists", true))
			logger().Info(setupPubsubCtx, "CRDT sync channel already exists",
				ion.String("channel", config.Pubsub_CRDTSync),
				ion.String("function", "Consensus.Start.setupPubsubChannels"))
		}
	} else {
		setupPubsubSpan.SetAttributes(
			attribute.String("crdt_channel", config.Pubsub_CRDTSync),
			attribute.Bool("crdt_channel_created", true),
		)
		logger().Info(setupPubsubCtx, "Successfully created CRDT sync channel",
			ion.String("channel", config.Pubsub_CRDTSync),
			ion.Int("allowed_peers", len(allowedPeers)),
			ion.Int("buddy_nodes", len(consensus.PeerList.MainPeers)),
			ion.String("function", "Consensus.Start.setupPubsubChannels"))
	}

	setupPubsubDuration := time.Since(setupPubsubStartTime).Seconds()
	setupPubsubSpan.SetAttributes(
		attribute.Float64("duration", setupPubsubDuration),
		attribute.String("status", "success"),
	)
	setupPubsubSpan.End()

	// Subscribe the sequencer to its own channel to receive votes from buddy nodes
	subscribeCtx, subscribeSpan := tracer.Start(trace_ctx, "Consensus.Start.subscribeToChannel")
	subscribeStartTime := time.Now().UTC()
	logger().Info(subscribeCtx, "Subscribing sequencer to consensus channel",
		ion.String("function", "Consensus.Start.subscribeToChannel"))

	globalVars := PubSubMessages.NewGlobalVariables()

	// Initialize PubSub BuddyNode for sequencer if not already done
	if !globalVars.IsPubSubNodeInitialized() {
		defaultBuddies := PubSubMessages.NewBuddiesBuilder(nil)
		pubSubBuddyNode := MessagePassing.NewBuddyNode(logger_ctx, consensus.Host, defaultBuddies, nil, consensus.gossipnode.GetGossipPubSub())
		globalVars.Set_PubSubNode(pubSubBuddyNode)
		subscribeSpan.SetAttributes(attribute.Bool("pubsub_node_initialized", true))
		logger().Info(subscribeCtx, "Initialized PubSubNode for sequencer",
			ion.String("function", "Consensus.Start.subscribeToChannel"))
	}

	// Now subscribe to the channel
	service := Service.NewSubscriptionService(consensus.gossipnode.GetGossipPubSub())
	if err := service.HandleStreamSubscriptionRequest(logger_ctx, config.PubSub_ConsensusChannel); err != nil {
		subscribeSpan.RecordError(err)
		logger().Warn(subscribeCtx, "Failed to subscribe sequencer to consensus channel",
			ion.Err(err),
			ion.String("channel", config.PubSub_ConsensusChannel),
			ion.String("function", "Consensus.Start.subscribeToChannel"))
	} else {
		subscribeSpan.SetAttributes(attribute.Bool("subscribed_to_consensus_channel", true))
		logger().Info(subscribeCtx, "Successfully subscribed to consensus channel for vote collection",
			ion.String("channel", config.PubSub_ConsensusChannel),
			ion.String("function", "Consensus.Start.subscribeToChannel"))
	}

	// Initialize listener node for vote collection
	listenerCtx, listenerSpan := tracer.Start(trace_ctx, "Consensus.Start.initializeListener")
	listenerStartTime := time.Now().UTC()
	logger().Info(listenerCtx, "Initializing listener node for vote collection",
		ion.String("function", "Consensus.Start.initializeListener"))

	consensus.ListenerNode = MessagePassing.NewListenerNode(logger_ctx, consensus.Host, consensus.ResponseHandler)
	listenerSpan.SetAttributes(
		attribute.String("protocol", string(config.SubmitMessageProtocol)),
		attribute.Bool("listener_initialized", true),
	)
	logger().Info(listenerCtx, "Listener node initialized for vote collection",
		ion.String("protocol", string(config.SubmitMessageProtocol)),
		ion.String("function", "Consensus.Start.initializeListener"))

	// Populate buddy nodes list for the global listener node
	allPeerIDs := make([]peer.ID, 0, len(consensus.PeerList.MainPeers)+len(consensus.PeerList.BackupPeers))
	allPeerIDs = append(allPeerIDs, consensus.PeerList.MainPeers...)
	allPeerIDs = append(allPeerIDs, consensus.PeerList.BackupPeers...)

	// Update the global listener node with buddy nodes
	globalListenerNode := PubSubMessages.NewGlobalVariables().Get_ForListner()
	if globalListenerNode != nil {
		globalListenerNode.BuddyNodes.Buddies_Nodes = allPeerIDs
		listenerSpan.SetAttributes(
			attribute.Int("buddy_nodes_count", len(allPeerIDs)),
			attribute.Int("main_peers", len(consensus.PeerList.MainPeers)),
			attribute.Int("backup_peers", len(consensus.PeerList.BackupPeers)),
		)
		logger().Info(listenerCtx, "Populated listener node with buddy nodes",
			ion.Int("total_buddies", len(allPeerIDs)),
			ion.Int("main_peers", len(consensus.PeerList.MainPeers)),
			ion.Int("backup_peers", len(consensus.PeerList.BackupPeers)),
			ion.String("function", "Consensus.Start.initializeListener"))
	}

	listenerDuration := time.Since(listenerStartTime).Seconds()
	listenerSpan.SetAttributes(
		attribute.Float64("duration", listenerDuration),
		attribute.String("status", "success"),
	)
	listenerSpan.End()

	subscribeDuration := time.Since(subscribeStartTime).Seconds()
	subscribeSpan.SetAttributes(
		attribute.Float64("duration", subscribeDuration),
		attribute.String("status", "success"),
	)
	subscribeSpan.End()

	// Event-driven flow: Request subscriptions → Verify → Broadcast votes → Process CRDT
	requestSubCtx, requestSubSpan := tracer.Start(trace_ctx, "Consensus.Start.requestSubscriptionPermission")
	requestSubStartTime := time.Now().UTC()
	logger().Info(requestSubCtx, "Requesting subscription permission",
		ion.String("function", "Consensus.Start.requestSubscriptionPermission"))

	if err := consensus.RequestSubscriptionPermission(); err != nil {
		requestSubSpan.RecordError(err)
		requestSubSpan.SetAttributes(attribute.String("status", "failed"))
		requestSubDuration := time.Since(requestSubStartTime).Seconds()
		requestSubSpan.SetAttributes(attribute.Float64("duration", requestSubDuration))
		ErrorMessage := fmt.Sprintf("CONSENSUSERROR.REQUESTSUBSCRIPTIONPERMISSION: Failed to request subscription permission: %v", err)
		logger().Error(requestSubCtx, "Failed to request subscription permission",
			err,
			ion.Float64("duration", requestSubDuration),
			ion.String("function", "Consensus.Start.requestSubscriptionPermission"))
		requestSubSpan.End()

		Alerts.NewAlertBuilder(alert_ctx).
			AlertName(helper.Alert_Consensus_FailedToRequestSubscriptionPermission).
			Status(Alerts.AlertStatusError).
			Severity(Alerts.SeverityError).
			Description(ErrorMessage).
			Send()
		return fmt.Errorf("%s", ErrorMessage)
	}

	requestSubDuration := time.Since(requestSubStartTime).Seconds()
	requestSubSpan.SetAttributes(
		attribute.Float64("duration", requestSubDuration),
		attribute.String("status", "success"),
	)
	logger().Info(requestSubCtx, "Subscription permission granted",
		ion.Float64("duration", requestSubDuration),
		ion.String("function", "Consensus.Start.requestSubscriptionPermission"))
	requestSubSpan.End()

	// CRITICAL FIX: Update the listener node to ONLY include the finalized MainPeers
	// This ensures that BFT consensus only waits for/accepts votes from the actual committee
	// and excludes any backup nodes that were connected but not selected as main peers.
	startUpdateListenerCtx, startUpdateListenerSpan := tracer.Start(trace_ctx, "Consensus.Start.updateListenerNode")
	logger().Info(startUpdateListenerCtx, "Updating listener node with finalized consensus committee",
		ion.Int("committee_size", len(consensus.PeerList.MainPeers)),
		ion.String("function", "Consensus.Start.updateListenerNode"))

	globalListenerNode = PubSubMessages.NewGlobalVariables().Get_ForListner()
	if globalListenerNode != nil {
		// Replace the previous "all candidates" list with the finalized "committee" list
		globalListenerNode.BuddyNodes.Buddies_Nodes = consensus.PeerList.MainPeers

		startUpdateListenerSpan.SetAttributes(
			attribute.Int("final_committee_size", len(globalListenerNode.BuddyNodes.Buddies_Nodes)),
			attribute.Bool("backup_peers_excluded", true),
		)

		// Log the final committee for debugging
		var peerIDStrings []string
		for _, peerID := range consensus.PeerList.MainPeers {
			peerIDStrings = append(peerIDStrings, peerID.String())
		}

		logger().Info(startUpdateListenerCtx, "Listener node updated with final committee",
			ion.Int("count", len(consensus.PeerList.MainPeers)),
			ion.String("committee_peers", strings.Join(peerIDStrings, ", ")),
			ion.String("function", "Consensus.Start.updateListenerNode"))
	}
	startUpdateListenerSpan.End()

	// Start event-driven flow in background
	// CRITICAL: Pass both trace_ctx and rootSpan to the goroutine
	// trace_ctx contains the trace information, and rootSpan needs to be ended
	// when the goroutine completes to ensure the complete trace is recorded
	common.LocalGRO.Go(GRO.SequencerConsensusThread, func(ctx context.Context) error {
		// Pass trace_ctx which contains the active trace context from the root span
		// Also pass rootSpan so it can be ended when the async flow completes
		// This ensures the root span stays open until all child spans are created and recorded
		consensus.startEventDrivenFlowAfterSubscriptionPermission(trace_ctx, rootSpan)
		return nil
	})

	// Finalize root span - but note: child spans in the goroutine will still be recorded
	// even though this span ends, because they're already created and linked to the trace
	totalDuration := time.Since(startTime).Seconds()
	rootSpan.SetAttributes(
		attribute.Float64("duration", totalDuration),
		attribute.String("status", "async_flow_started"),
		attribute.Bool("async_flow_running", true),
	)
	logger().Info(trace_ctx, "Consensus Start completed, async flow started",
		ion.Float64("total_duration", totalDuration),
		ion.String("function", "Consensus.Start"))

	// Note: We don't cancel trace_ctx here because the goroutine needs it
	// The trace will remain active until all child spans complete
	return nil
}

// RequestSubscriptionPermission asks all buddy nodes for permission to subscribe to the consensus channel
// Ensures: 1 creator + MaxMainPeers subscribers = MaxMainPeers + 1 total nodes
func (consensus *Consensus) RequestSubscriptionPermission() error {
	logger_ctx := context.Background()
	tracer := logger().Tracer("Consensus")
	trace_ctx, span := tracer.Start(logger_ctx, "Consensus.RequestSubscriptionPermission")
	defer span.End()

	startTime := time.Now().UTC()
	span.SetAttributes(attribute.String("channel", consensus.Channel))

	logger().Info(trace_ctx, "Requesting subscription permission from buddy nodes",
		ion.String("channel", consensus.Channel),
		ion.String("function", "Consensus.RequestSubscriptionPermission"))

	if consensus.gossipnode == nil {
		err := fmt.Errorf("GossipPubSub not initialized")
		span.RecordError(err)
		span.SetAttributes(attribute.String("status", "validation_failed"))
		return err
	}

	// Validate consensus configuration first
	if err := ValidateConsensusConfiguration(consensus); err != nil {
		span.RecordError(err)
		span.SetAttributes(attribute.String("status", "validation_failed"))
		logger().Error(trace_ctx, "Invalid consensus configuration",
			err,
			ion.String("function", "Consensus.RequestSubscriptionPermission"))
		return fmt.Errorf("invalid consensus configuration: %w", err)
	}

	// Use the AskForSubscription function from Communication.go
	err := AskForSubscription(consensus.ListenerNode, consensus.Channel, consensus)
	if err != nil {
		span.RecordError(err)
		span.SetAttributes(attribute.String("status", "failed"))
		duration := time.Since(startTime).Seconds()
		span.SetAttributes(attribute.Float64("duration", duration))
		logger().Error(trace_ctx, "Failed to get subscription permission",
			err,
			ion.Float64("duration", duration),
			ion.String("function", "Consensus.RequestSubscriptionPermission"))
		return fmt.Errorf("failed to get subscription permission: %w", err)
	}

	duration := time.Since(startTime).Seconds()
	span.SetAttributes(
		attribute.Float64("duration", duration),
		attribute.String("status", "success"),
		attribute.Int("expected_subscribers", committeeSize()),
	)
	logger().Info(trace_ctx, "Successfully obtained subscription permission",
		ion.Int("expected_subscribers", committeeSize()),
		ion.Float64("duration", duration),
		ion.String("function", "Consensus.RequestSubscriptionPermission"))
	return nil
}

// startEventDrivenFlowAfterSubscriptionPermission orchestrates the consensus flow after
// subscription permission has already been granted.
//
// Flow: Verify subscriptions → Broadcast vote trigger → Process CRDT
// Note: This runs in a goroutine. The traceCtx parameter should be the trace context
// from the parent span (trace_ctx from Start()). The parentRootSpan is the root span
// from Start() that needs to be ended when this function completes to ensure the complete
// trace is recorded with all child spans.
func (consensus *Consensus) startEventDrivenFlowAfterSubscriptionPermission(traceCtx context.Context, parentRootSpan ion.Span) {
	tracer := logger().Tracer("Consensus")
	// Create a child span from the parent trace context
	// traceCtx contains the trace information, so this span will be linked to the parent
	trace_ctx, asyncFlowSpan := tracer.Start(traceCtx, "Consensus.startEventDrivenFlowAfterSubscriptionPermission")
	// IMPORTANT: defer ensures both spans are recorded when this function completes
	// First end the async flow span, then end the parent root span
	defer func() {
		asyncFlowSpan.End()
		// End the parent root span after all child spans are complete
		// This ensures the complete trace is recorded with proper parent-child relationships
		parentRootSpan.End()
	}()
	// Round timing (W1): every return before the wait goroutine takes over
	// ends the round here.
	flowFailReason, handedOff := metrics.ReasonSetupFailed, false
	defer func() {
		if !handedOff {
			consensus.finishRound(traceCtx, metrics.OutcomeFailed, flowFailReason)
		}
	}()

	startTime := time.Now().UTC()
	logger().Info(trace_ctx, "Starting event-driven consensus flow",
		ion.String("function", "Consensus.startEventDrivenFlowAfterSubscriptionPermission"))

	if common.LocalGRO == nil {
		var err error
		common.LocalGRO, err = common.InitializeGRO(GRO.SequencerConsensusLocal)
		if err != nil {
			asyncFlowSpan.RecordError(err)
			asyncFlowSpan.SetAttributes(attribute.String("status", "gro_init_failed"))
			logger().Error(trace_ctx, "Failed to initialize local gro",
				err,
				ion.String("function", "Consensus.startEventDrivenFlowAfterSubscriptionPermission"))
			// End spans before returning
			asyncFlowSpan.End()
			parentRootSpan.End()
			return
		}
	}
	// Context for the alerts
	alert_ctx := trace_ctx

	// Step 2: Verify subscriptions (with retry mechanism)
	verifyCtx, verifySpan := tracer.Start(trace_ctx, "Consensus.startEventDrivenFlow.verifySubscriptions")
	verifyStartTime := time.Now().UTC()
	logger().Info(verifyCtx, "Verifying subscriptions",
		ion.String("function", "Consensus.startEventDrivenFlow.verifySubscriptions"))

	// Optimization: Since we now wait for the mesh to form inside VerifySubscriptions,
	// we can reduce the retry parameters significantly.
	maxRetries := 2
	retryDelay := 50 * time.Millisecond
	verifySpan.SetAttributes(
		attribute.Int("max_retries", maxRetries),
		attribute.Float64("retry_delay_seconds", retryDelay.Seconds()),
	)

	for attempt := 1; attempt <= maxRetries; attempt++ {
		verifySpan.SetAttributes(attribute.Int("attempt", attempt))
		if err := consensus.VerifySubscriptions(trace_ctx); err != nil {
			if attempt < maxRetries {
				logger().Warn(verifyCtx, "Verification attempt failed, retrying",
					ion.Err(err),
					ion.Int("attempt", attempt),
					ion.Int("max_retries", maxRetries),
					ion.Float64("retry_delay_seconds", retryDelay.Seconds()),
					ion.String("function", "Consensus.startEventDrivenFlow.verifySubscriptions"))
				time.Sleep(retryDelay)
				continue
			}
			verifySpan.RecordError(err)
			logger().Warn(verifyCtx, "Subscription verification failed after all retries, continuing anyway",
				ion.Err(err),
				ion.Int("attempts", maxRetries),
				ion.String("function", "Consensus.startEventDrivenFlow.verifySubscriptions"))
		} else {
			verifySpan.SetAttributes(attribute.String("status", "success"))
			logger().Info(verifyCtx, "Subscriptions verified successfully",
				ion.Int("attempt", attempt),
				ion.String("function", "Consensus.startEventDrivenFlow.verifySubscriptions"))
			break
		}
	}

	verifyDuration := time.Since(verifyStartTime).Seconds()
	verifySpan.SetAttributes(attribute.Float64("duration", verifyDuration))
	verifySpan.End()

	// Step 3: Broadcast vote trigger (only after subscriptions are verified/attempted)
	broadcastCtx, broadcastSpan := tracer.Start(trace_ctx, "Consensus.startEventDrivenFlow.broadcastVoteTrigger")
	broadcastStartTime := time.Now().UTC()
	logger().Info(broadcastCtx, "Broadcasting vote trigger",
		ion.String("function", "Consensus.startEventDrivenFlow.broadcastVoteTrigger"))

	if consensus.ZKBlockData == nil {
		err := fmt.Errorf("CONSENSUSERROR.BROADCASTVOTETRIGGER: ZKBlockData not set, cannot broadcast vote trigger")
		broadcastSpan.RecordError(err)
		broadcastSpan.SetAttributes(attribute.String("status", "zkblockdata_not_set"))
		broadcastDuration := time.Since(broadcastStartTime).Seconds()
		broadcastSpan.SetAttributes(attribute.Float64("duration", broadcastDuration))
		ErrorMessage := err.Error()
		logger().Error(broadcastCtx, "ZKBlockData not set, cannot broadcast vote trigger",
			err,
			ion.Float64("duration", broadcastDuration),
			ion.String("function", "Consensus.startEventDrivenFlow.broadcastVoteTrigger"))
		broadcastSpan.End()

		Alerts.NewAlertBuilder(alert_ctx).
			AlertName(helper.Alert_Consensus_ZKBlockDataNotSet).
			Status(Alerts.AlertStatusError).
			Severity(Alerts.SeverityError).
			Description(ErrorMessage).
			Send()
		return
	}

	flowFailReason = metrics.ReasonTriggerFailed
	// Mark the trigger BEFORE sending: BroadcastVoteTrigger returns only when
	// the send to the slowest voter has finished, and fast voters' votes
	// arrive (and are timed from here) before that.
	consensus.timing.MarkTrigger()
	if err := consensus.BroadcastVoteTrigger(); err != nil {
		broadcastSpan.RecordError(err)
		broadcastSpan.SetAttributes(attribute.String("status", "failed"))
		broadcastDuration := time.Since(broadcastStartTime).Seconds()
		broadcastSpan.SetAttributes(attribute.Float64("duration", broadcastDuration))
		ErrorMessage := fmt.Sprintf("CONSENSUSERROR.BROADCASTVOTETRIGGER: BroadcastVoteTrigger failed: %v", err)
		logger().Error(broadcastCtx, "BroadcastVoteTrigger failed",
			err,
			ion.Float64("duration", broadcastDuration),
			ion.String("function", "Consensus.startEventDrivenFlow.broadcastVoteTrigger"))
		broadcastSpan.End()

		Alerts.NewAlertBuilder(alert_ctx).
			AlertName(helper.Alert_Consensus_FailedToBroadcastVoteTrigger).
			Status(Alerts.AlertStatusError).
			Severity(Alerts.SeverityError).
			Description(ErrorMessage).
			Send()
		return
	}

	consensus.markRoundStep(metrics.StepTriggerSent)
	broadcastDuration := time.Since(broadcastStartTime).Seconds()
	broadcastSpan.SetAttributes(
		attribute.Float64("duration", broadcastDuration),
		attribute.String("status", "success"),
	)
	logger().Info(broadcastCtx, "Vote trigger broadcast successfully",
		ion.Float64("duration", broadcastDuration),
		ion.String("function", "Consensus.startEventDrivenFlow.broadcastVoteTrigger"))
	broadcastSpan.End()

	// Step 4: Wait for votes to be collected and processed, then print CRDT state and process votes
	processVotesCtx, processVotesSpan := tracer.Start(trace_ctx, "Consensus.startEventDrivenFlow.processVotes")
	processVotesStartTime := time.Now().UTC()
	logger().Info(processVotesCtx, "Waiting for votes to be collected and processed",
		ion.String("function", "Consensus.startEventDrivenFlow.processVotes"))

	// TODO: Replace this with actual event-driven trigger from vote collection completion
	// For now, use a delay but log that it should be event-driven
	handedOff = true // the wait goroutine below ends the round from here on
	common.LocalGRO.Go(GRO.SequencerRequestEventDrivenFlowThread, func(ctx context.Context) error {
		processCtx, processSpan := tracer.Start(processVotesCtx, "Consensus.startEventDrivenFlow.processVotes.waitAndProcess")
		defer processSpan.End()

		// Wait for votes to be collected (this should be replaced with event-driven trigger)
		waitTime := voteCollectionWait()
		processSpan.SetAttributes(attribute.Float64("wait_time_seconds", waitTime.Seconds()))
		logger().Info(processCtx, "Waiting for vote collection",
			ion.Float64("wait_time_seconds", waitTime.Seconds()),
			ion.String("function", "Consensus.startEventDrivenFlow.processVotes.waitAndProcess"))
		// Wait, but stop at shutdown: GRO cancels ctx and waits for this
		// goroutine, and votes must not be processed while the node shuts down.
		select {
		case <-ctx.Done():
			logger().Info(processCtx, "Shutdown during vote collection wait; votes not processed",
				ion.String("function", "Consensus.startEventDrivenFlow.processVotes.waitAndProcess"))
			consensus.finishRound(processCtx, metrics.OutcomeFailed, metrics.ReasonShutdown)
			return nil
		case <-consensus.votesInOrTimeout(ctx, waitTime):
		}
		// The early wait also ends at shutdown; votes must not be processed then.
		if ctx.Err() != nil {
			logger().Info(processCtx, "Shutdown during vote collection wait; votes not processed",
				ion.String("function", "Consensus.startEventDrivenFlow.processVotes.waitAndProcess"))
			consensus.finishRound(processCtx, metrics.OutcomeFailed, metrics.ReasonShutdown)
			return nil
		}
		consensus.timing.MarkWaitEnd()

		// Print CRDT state
		printCtx, printSpan := tracer.Start(processCtx, "Consensus.startEventDrivenFlow.processVotes.printCRDTState")
		printStartTime := time.Now().UTC()
		logger().Info(printCtx, "Triggering CRDT state print",
			ion.String("function", "Consensus.startEventDrivenFlow.processVotes.printCRDTState"))

		if err := consensus.PrintCRDTState(printCtx); err != nil {
			printSpan.RecordError(err)
			printSpan.SetAttributes(attribute.String("status", "failed"))
			printDuration := time.Since(printStartTime).Seconds()
			printSpan.SetAttributes(attribute.Float64("duration", printDuration))
			logger().Error(printCtx, "PrintCRDTState failed",
				err,
				ion.Float64("duration", printDuration),
				ion.String("function", "Consensus.startEventDrivenFlow.processVotes.printCRDTState"))
		} else {
			printDuration := time.Since(printStartTime).Seconds()
			printSpan.SetAttributes(
				attribute.Float64("duration", printDuration),
				attribute.String("status", "success"),
			)
			logger().Info(printCtx, "CRDT state printed successfully",
				ion.Float64("duration", printDuration),
				ion.String("function", "Consensus.startEventDrivenFlow.processVotes.printCRDTState"))
		}
		printSpan.End()

		// Process vote collection
		collectCtx, collectSpan := tracer.Start(processCtx, "Consensus.startEventDrivenFlow.processVotes.processVoteCollection")
		collectStartTime := time.Now().UTC()
		logger().Info(collectCtx, "Triggering vote collection and processing",
			ion.String("function", "Consensus.startEventDrivenFlow.processVotes.processVoteCollection"))

		if err := consensus.ProcessVoteCollection(); err != nil {
			consensus.finishRound(collectCtx, metrics.OutcomeFailed, metrics.ReasonCollectFailed)
			collectSpan.RecordError(err)
			collectSpan.SetAttributes(attribute.String("status", "failed"))
			collectDuration := time.Since(collectStartTime).Seconds()
			collectSpan.SetAttributes(attribute.Float64("duration", collectDuration))
			logger().Error(collectCtx, "ProcessVoteCollection failed",
				err,
				ion.Float64("duration", collectDuration),
				ion.String("function", "Consensus.startEventDrivenFlow.processVotes.processVoteCollection"))
		} else {
			collectDuration := time.Since(collectStartTime).Seconds()
			collectSpan.SetAttributes(
				attribute.Float64("duration", collectDuration),
				attribute.String("status", "success"),
			)
			logger().Info(collectCtx, "Vote collection and processing initiated successfully",
				ion.Float64("duration", collectDuration),
				ion.String("function", "Consensus.startEventDrivenFlow.processVotes.processVoteCollection"))
		}
		collectSpan.End()

		processDuration := time.Since(processVotesStartTime).Seconds()
		processSpan.SetAttributes(
			attribute.Float64("duration", processDuration),
			attribute.String("status", "success"),
		)
		return nil
	})

	processVotesDuration := time.Since(processVotesStartTime).Seconds()
	processVotesSpan.SetAttributes(attribute.Float64("duration", processVotesDuration))
	processVotesSpan.End()

	totalDuration := time.Since(startTime).Seconds()
	asyncFlowSpan.SetAttributes(
		attribute.Float64("duration", totalDuration),
		attribute.String("status", "success"),
	)
	logger().Info(trace_ctx, "Event-driven consensus flow completed",
		ion.Float64("total_duration", totalDuration),
		ion.String("function", "Consensus.startEventDrivenFlowAfterSubscriptionPermission"))
}

// VerifySubscriptions checks if nodes are actually subscribed to the pubsub channel
// This method now uses the new pubsub-based verification system
func (consensus *Consensus) VerifySubscriptions(logger_ctx context.Context) error {
	tracer := logger().Tracer("Consensus")
	trace_ctx, span := tracer.Start(logger_ctx, "Consensus.VerifySubscriptions")
	defer span.End()

	startTime := time.Now().UTC()
	logger().Info(trace_ctx, "Starting subscription verification using pubsub messaging",
		ion.String("function", "Consensus.VerifySubscriptions"))

	if consensus.gossipnode == nil {
		err := fmt.Errorf("GossipPubSub not initialized for consensus")
		span.RecordError(err)
		span.SetAttributes(attribute.String("status", "validation_failed"))
		return err
	}

	// Use the new VerifySubscriptions function from Communication.go
	verifiedPeerIDs, err := VerifySubscriptions(trace_ctx, consensus.gossipnode.GetGossipPubSub(), consensus)
	if err != nil {
		span.RecordError(err)
		span.SetAttributes(attribute.String("status", "failed"))
		duration := time.Since(startTime).Seconds()
		span.SetAttributes(attribute.Float64("duration", duration))
		logger().Error(trace_ctx, "Failed to verify subscriptions",
			err,
			ion.Float64("duration", duration),
			ion.String("function", "Consensus.VerifySubscriptions"))
		return fmt.Errorf("failed to verify subscriptions: %v", err)
	}

	span.SetAttributes(attribute.Int("verified_peers_count", len(verifiedPeerIDs)))
	logger().Info(trace_ctx, "Received verification responses from peers",
		ion.Int("verified_peers", len(verifiedPeerIDs)),
		ion.Int("expected_peers", committeeSize()),
		ion.String("function", "Consensus.VerifySubscriptions"))

	// Verify we have at least a BFT quorum of subscribers (not the full committee —
	// see Sequencer/committee_quorum.go).
	if minVerified := requiredMainPeers(); len(verifiedPeerIDs) < minVerified {
		err := fmt.Errorf("insufficient verified peers: got %d, need at least %d (BFT quorum; committee cap %d)", len(verifiedPeerIDs), minVerified, committeeSize())
		span.RecordError(err)
		span.SetAttributes(attribute.String("status", "count_mismatch"))
		duration := time.Since(startTime).Seconds()
		span.SetAttributes(attribute.Float64("duration", duration))
		logger().Error(trace_ctx, "Incorrect number of verified peers",
			err,
			ion.Int("got", len(verifiedPeerIDs)),
			ion.Int("expected", committeeSize()),
			ion.Float64("duration", duration),
			ion.String("function", "Consensus.VerifySubscriptions"))
		return err
	}

	// Log all verified PeerIDs
	for connectionPeerID, responsePeerID := range verifiedPeerIDs {
		logger().Info(trace_ctx, "Verified subscription",
			ion.String("connection_peer", connectionPeerID.String()),
			ion.String("response_peer", responsePeerID),
			ion.String("function", "Consensus.VerifySubscriptions"))
	}

	duration := time.Since(startTime).Seconds()
	span.SetAttributes(
		attribute.Float64("duration", duration),
		attribute.String("status", "success"),
	)
	logger().Info(trace_ctx, "Subscription verification successful",
		ion.Int("verified_peers", len(verifiedPeerIDs)),
		ion.Float64("duration", duration),
		ion.String("function", "Consensus.VerifySubscriptions"))
	return nil
}

// BroadcastVoteTrigger broadcasts a vote trigger message to all subscribed peers
// This initiates the voting process by sending vote trigger broadcasts
func (consensus *Consensus) BroadcastVoteTrigger() error {
	logger_ctx := context.Background()
	tracer := logger().Tracer("Consensus")
	trace_ctx, span := tracer.Start(logger_ctx, "Consensus.BroadcastVoteTrigger")
	defer span.End()

	startTime := time.Now().UTC()
	logger().Info(trace_ctx, "Broadcasting vote trigger",
		ion.String("function", "Consensus.BroadcastVoteTrigger"))

	if consensus.gossipnode == nil {
		err := fmt.Errorf("GossipPubSub not initialized for consensus")
		span.RecordError(err)
		span.SetAttributes(attribute.String("status", "validation_failed"))
		logger().Error(trace_ctx, "GossipPubSub not initialized",
			err,
			ion.String("function", "Consensus.BroadcastVoteTrigger"))
		return err
	}

	if consensus.ZKBlockData == nil {
		err := fmt.Errorf("ZKBlockData not set - cannot trigger voting")
		span.RecordError(err)
		span.SetAttributes(attribute.String("status", "zkblockdata_not_set"))
		logger().Error(trace_ctx, "ZKBlockData not set",
			err,
			ion.String("function", "Consensus.BroadcastVoteTrigger"))
		return err
	}

	span.SetAttributes(
		attribute.String("host_id", consensus.Host.ID().String()),
		attribute.String("block_hash", consensus.ZKBlockData.GetZKBlock().BlockHash.Hex()),
	)

	// Use the messaging.BroadcastVoteTrigger function to broadcast the vote trigger
	if err := messaging.BroadcastVoteTrigger(consensus.Host, consensus.ZKBlockData); err != nil {
		span.RecordError(err)
		span.SetAttributes(attribute.String("status", "failed"))
		duration := time.Since(startTime).Seconds()
		span.SetAttributes(attribute.Float64("duration", duration))
		logger().Error(trace_ctx, "Failed to broadcast vote trigger",
			err,
			ion.Float64("duration", duration),
			ion.String("function", "Consensus.BroadcastVoteTrigger"))
		return fmt.Errorf("failed to broadcast vote trigger: %w", err)
	}

	duration := time.Since(startTime).Seconds()
	span.SetAttributes(
		attribute.Float64("duration", duration),
		attribute.String("status", "success"),
	)
	logger().Info(trace_ctx, "Vote trigger broadcast completed successfully",
		ion.Float64("duration", duration),
		ion.String("function", "Consensus.BroadcastVoteTrigger"))
	return nil
}

// PrintCRDTState prints the current state of the CRDT (read-only operation)
func (consensus *Consensus) PrintCRDTState(logger_ctx context.Context) error {
	tracer := logger().Tracer("Consensus")
	trace_ctx, span := tracer.Start(logger_ctx, "Consensus.PrintCRDTState")
	defer span.End()

	startTime := time.Now().UTC()
	logger().Info(trace_ctx, "Printing CRDT state",
		ion.String("function", "Consensus.PrintCRDTState"))

	listenerNode := PubSubMessages.NewGlobalVariables().Get_ForListner()
	if listenerNode == nil || listenerNode.CRDTLayer == nil {
		err := fmt.Errorf("listener node or CRDT layer not initialized")
		span.RecordError(err)
		span.SetAttributes(attribute.String("status", "validation_failed"))
		logger().Error(trace_ctx, "Listener node or CRDT layer not initialized",
			err,
			ion.String("function", "Consensus.PrintCRDTState"))
		return err
	}

	if consensus.ZKBlockData == nil || consensus.ZKBlockData.GetZKBlock() == nil {
		err := fmt.Errorf("ZKBlockData not initialized")
		span.RecordError(err)
		span.SetAttributes(attribute.String("status", "validation_failed"))
		logger().Error(trace_ctx, "ZKBlockData not initialized",
			err,
			ion.String("function", "Consensus.PrintCRDTState"))
		return err
	}

	blockHash := consensus.ZKBlockData.GetZKBlock().BlockHash.Hex()
	span.SetAttributes(
		attribute.String("block_hash", blockHash),
		attribute.String("peer_id", listenerNode.PeerID.String()),
	)

	consensus.printCRDTHeader(listenerNode)
	consensus.printCRDTVotes(trace_ctx, listenerNode)
	consensus.printCRDTFooter()

	duration := time.Since(startTime).Seconds()
	span.SetAttributes(
		attribute.Float64("duration", duration),
		attribute.String("status", "success"),
	)
	logger().Info(trace_ctx, "CRDT state printed successfully",
		ion.Float64("duration", duration),
		ion.String("function", "Consensus.PrintCRDTState"))

	return nil
}

// printCRDTHeader prints the header information for CRDT state
func (consensus *Consensus) printCRDTHeader(listenerNode *PubSubMessages.BuddyNode) {
	logger().Info(context.Background(), "CRDT State - Sequencer - Start")
	logger().Info(context.Background(), "CRDT State", ion.String("peer_id", listenerNode.PeerID.String()), ion.String("timestamp", time.Now().UTC().Format(time.RFC3339)), ion.String("block_hash", consensus.ZKBlockData.GetZKBlock().BlockHash.String()))
}

// printCRDTVotes prints vote information from CRDT
func (consensus *Consensus) printCRDTVotes(logger_ctx context.Context, listenerNode *PubSubMessages.BuddyNode) {
	tracer := logger().Tracer("Consensus")
	trace_ctx, span := tracer.Start(logger_ctx, "Consensus.printCRDTVotes")
	defer span.End()

	startTime := time.Now().UTC()
	logger().Info(trace_ctx, "Printing CRDT votes",
		ion.String("function", "Consensus.printCRDTVotes"))

	// Votes are stored under per-peer-ID keys, not the literal "vote".
	// Use ProcessVotesFromCRDT which iterates GetAllCRDTs() correctly.
	// GetVotesFromCRDT(..."vote") always returns found=false and is removed.
	blockHash := consensus.ZKBlockData.GetZKBlock().BlockHash.Hex()
	blockHeight := consensus.ZKBlockData.GetZKBlock().BlockNumber
	voteResult, _, _, _, voteErr := MessagePassingStructs.ProcessVotesFromCRDT(trace_ctx, listenerNode, blockHash, blockHeight)
	if voteErr != nil || voteResult == 0 {
		span.SetAttributes(
			attribute.Int("votes_count", 0),
			attribute.Bool("votes_exist", false),
		)
		logger().Info(trace_ctx, "Votes in CRDT", ion.Int("vote_count", 0))
		logger().Info(trace_ctx, "No votes in CRDT yet",
			ion.String("function", "Consensus.printCRDTVotes"))
		return
	}
	// Build a synthetic slice so the rest of the function (yesVotes/noVotes count) works.
	var votes []string
	if voteResult > 0 {
		votes = append(votes, `{"vote":1,"block_hash":"`+blockHash+`"}`)
	} else {
		votes = append(votes, `{"vote":-1,"block_hash":"`+blockHash+`"}`)
	}
	exists := true
	_ = exists

	span.SetAttributes(attribute.Int("votes_count", len(votes)))
	logger().Info(trace_ctx, "Total votes in CRDT", ion.Int("vote_count", len(votes)))

	yesVotes := 0
	noVotes := 0

	for i, vote := range votes {
		var voteData map[string]interface{}
		if err := json.Unmarshal([]byte(vote), &voteData); err != nil {
			span.RecordError(err)
			logger().Warn(trace_ctx, "Failed to parse vote",
				ion.Err(err),
				ion.Int("vote_index", i+1),
				ion.String("function", "Consensus.printCRDTVotes"))
			logger().Error(trace_ctx, "Vote parsing error", fmt.Errorf("invalid vote"), ion.Int("vote_index", i+1))
			continue
		}

		voteValue := voteData["vote"]
		blockHash := voteData["block_hash"]

		if voteValue == float64(1) {
			yesVotes++
		} else if voteValue == float64(-1) {
			noVotes++
		}

		logger().Debug(trace_ctx, "Processing vote", ion.Int("vote_index", i+1))
		logger().Debug(trace_ctx, "Vote value", ion.String("value", fmt.Sprintf("%v", voteValue)))
		logger().Debug(trace_ctx, "Vote block hash", ion.String("block_hash", fmt.Sprintf("%v", blockHash)))
	}

	span.SetAttributes(
		attribute.Int("yes_votes", yesVotes),
		attribute.Int("no_votes", noVotes),
	)

	logger().Info(trace_ctx, "Vote summary", ion.Int("yes_votes", yesVotes), ion.Int("no_votes", noVotes), ion.Int("total_votes", len(votes)))

	// Explorer lifecycle: EXECUTING (voting) — surface the live vote tally for this
	// block's txs. Best-effort, guarded; never affects consensus. "22 nodes voted"
	// = VotesReceived; yes/no split shown alongside.
	lifecycle.MarkExecuting(blockHeight, lifecycle.Progress{
		SubStage:      "voting",
		VotesReceived: len(votes),
		YesVotes:      yesVotes,
		NoVotes:       noVotes,
	})

	duration := time.Since(startTime).Seconds()
	span.SetAttributes(
		attribute.Float64("duration", duration),
		attribute.String("status", "success"),
	)
	logger().Info(trace_ctx, "CRDT votes printed",
		ion.Int("total_votes", len(votes)),
		ion.Int("yes_votes", yesVotes),
		ion.Int("no_votes", noVotes),
		ion.Float64("duration", duration),
		ion.String("function", "Consensus.printCRDTVotes"))
}

// printCRDTFooter prints the footer for CRDT state
func (consensus *Consensus) printCRDTFooter() {
	logger().Info(context.Background(), "CRDT State - Sequencer - End")
}

// ProcessVoteCollection orchestrates the vote collection and processing flow
// This manages the state flag and coordinates vote collection, verification, and block processing
func (consensus *Consensus) ProcessVoteCollection() error {
	logger_ctx := context.Background()
	tracer := logger().Tracer("Consensus")
	trace_ctx, span := tracer.Start(logger_ctx, "Consensus.ProcessVoteCollection")
	defer span.End()

	startTime := time.Now().UTC()
	span.SetAttributes(attribute.Float64("duration", startTime.Sub(startTime).Seconds()))
	logger().Info(trace_ctx, "Processing vote collection",
		ion.String("function", "Consensus.ProcessVoteCollection"))

	if common.LocalGRO == nil {
		var err error
		common.LocalGRO, err = common.InitializeGRO(GRO.SequencerConsensusLocal)
		if err != nil {
			span.RecordError(err)
			span.SetAttributes(attribute.String("status", "gro_init_failed"))
			logger().Error(trace_ctx, "Failed to initialize local gro",
				err,
				ion.String("function", "Consensus.ProcessVoteCollection"))
			return fmt.Errorf("CONSENSUSERROR.PROCESSVOTECOLLECTION: failed to initialize local gro: %v", err)
		}
	}
	if consensus.ZKBlockData == nil || consensus.ZKBlockData.GetZKBlock() == nil {
		err := fmt.Errorf("ZKBlockData not initialized")
		span.RecordError(err)
		span.SetAttributes(attribute.String("status", "validation_failed"))
		return err
	}

	// Guard against concurrent calls for the same block (single atomic check)
	currentBlockHash := consensus.ZKBlockData.GetZKBlock().BlockHash.String()
	span.SetAttributes(attribute.String("block_hash", currentBlockHash))
	consensus.mu.Lock()
	if consensus.isProcessingVotes && consensus.processedBlockHash == currentBlockHash {
		consensus.mu.Unlock()
		span.SetAttributes(attribute.Bool("already_processing", true), attribute.String("status", "skipped"))
		logger().Info(trace_ctx, "Vote processing already in progress, skipping duplicate call",
			ion.String("block_hash", currentBlockHash),
			ion.String("function", "Consensus.ProcessVoteCollection"))
		return nil
	}
	consensus.isProcessingVotes = true
	consensus.processedBlockHash = currentBlockHash
	consensus.mu.Unlock()

	// Ensure we unlock even if function returns early
	defer func() {
		consensus.mu.Lock()
		consensus.isProcessingVotes = false
		consensus.mu.Unlock()
	}()

	// Process vote collection asynchronously
	common.LocalGRO.Go(GRO.SequencerVoteCollectionThread, func(ctx context.Context) error {
		processCtx, processSpan := tracer.Start(trace_ctx, "Consensus.ProcessVoteCollection.process")
		defer processSpan.End()

		listenerNode := PubSubMessages.NewGlobalVariables().Get_ForListner()
		if listenerNode == nil {
			err := fmt.Errorf("listener node not available for vote collection")
			processSpan.RecordError(err)
			processSpan.SetAttributes(attribute.String("status", "listener_not_available"))
			logger().Error(processCtx, "Listener node not available for vote collection",
				err,
				ion.String("function", "Consensus.ProcessVoteCollection.process"))
			consensus.finishRound(processCtx, metrics.OutcomeFailed, metrics.ReasonCollectFailed)
			return nil
		}

		// Step 1: Collect vote results from buddy nodes
		collectCtx, collectSpan := tracer.Start(processCtx, "Consensus.ProcessVoteCollection.collectVoteResults")
		collectStartTime := time.Now().UTC()
		blsResults := consensus.CollectVoteResultsFromBuddies(listenerNode)
		// The committee's actual vote responses this round. At a locked height
		// blsResults is replaced below by the COMMIT responses, which drop every
		// member who voted no in (or never reached) the prepare round — so the
		// reputation step must classify against THESE, not the commits, or an
		// honest prepare-round dissenter is seen as Absent (a fault) instead of
		// a dissenter (zero/positive delta). Identical to blsResults on the
		// non-locked path, where no replacement happens. (#1)
		reputationResponses := blsResults
		// Committee locking rule: those were PREPAREs. Form the prepare
		// certificate and collect COMMITs on it; the COMMITs are the block
		// certificate from here on.
		if messaging.LockingActive(consensus.ZKBlockData.GetZKBlock().BlockNumber) {
			blsResults = consensus.lockingCommitRound(collectCtx, blsResults)
			consensus.markRoundStep(metrics.StepCommitsCollected)
		}
		collectDuration := time.Since(collectStartTime).Seconds()
		collectSpan.SetAttributes(
			attribute.Int("bls_results_count", len(blsResults)),
			attribute.Float64("duration", collectDuration),
		)
		logger().Info(collectCtx, "Collected vote results from buddies",
			ion.Int("bls_results", len(blsResults)),
			ion.Float64("duration", collectDuration),
			ion.String("function", "Consensus.ProcessVoteCollection.collectVoteResults"))
		collectSpan.End()

		// Step 2: Verify consensus with BLS signatures
		verifyCtx, verifySpan := tracer.Start(processCtx, "Consensus.ProcessVoteCollection.verifyConsensus")
		verifyStartTime := time.Now().UTC()
		consensusReached := consensus.VerifyConsensusWithBLS(blsResults)
		consensus.markRoundStep(metrics.StepCertVerified)
		verifyDuration := time.Since(verifyStartTime).Seconds()
		verifySpan.SetAttributes(
			attribute.Bool("consensus_reached", consensusReached),
			attribute.Float64("duration", verifyDuration),
		)
		logger().Info(verifyCtx, "Consensus verification completed",
			ion.Bool("consensus_reached", consensusReached),
			ion.Float64("duration", verifyDuration),
			ion.String("function", "Consensus.ProcessVoteCollection.verifyConsensus"))
		verifySpan.End()

		// B1 (Architecture §4.2a, §10 decision 10) — stash the certificate that

		// Only on a reached consensus: a failed round produces no certificate,
		// and recording a partial one would let a rejected block's signatures
		// feed the fallback fold. The certificate has to be carried by the next
		// block rather than this one because the buddies sign THIS block's hash
		// — see messaging/entropy_aggsig.go for the full reasoning.
		//
		// Read-only with respect to the consensus decision: it copies already-
		// verified responses and cannot change consensusReached. No-op unless
		// JMDN_AVC_AGG_CERT=1.
		if consensusReached && consensus.ZKBlockData != nil && consensus.ZKBlockData.GetZKBlock() != nil {
			messaging.RecordCommitCertificate(consensus.ZKBlockData.GetZKBlock().BlockNumber, blsResults)
		}

		// (Reputation) Classify each committee member's behavior this round and
		// log the score deltas. This is a future-SELECTION signal: it never
		// feeds the 2f+1 tally and never blocks a vote. It is NOT inert,
		// though: the sequencer pushes these scores to the seed as selection
		// weights (reputation_seed_push.go), and NodeSelection drops peers whose
		// weight leaves the band - so who gets classified here decides who can
		// be a candidate later. A classified peer with no collected response is
		// Absent; dissent against the outcome carries zero delta by design (see
		// internal/reputation). Kill switch: JMDN_REPUTATION_OBSERVE=0.
		if reputation.Enabled {
			// Classify against the round's actual vote responses
			// (reputationResponses), not the certificate responses: at a locked
			// height the latter are the COMMITs, which omit honest no-voters and
			// would misclassify them as Absent. (#1)
			votes := make(map[string]bool, len(reputationResponses))
			for _, r := range reputationResponses {
				votes[r.PeerID] = r.Agree
			}
			var committee []string
			if messaging.CommitteeV2Enabled {
				// Under v2, MainPeers can hold unseated peers that were never
				// put on the block's buddy list and so were never asked to
				// vote. Classify only the peers that were asked; see
				// reputation_committee.go for the false-Absent feedback loop
				// this prevents.
				committee = ReputationCommittee(consensus.PeerList.MainPeers, consensus.ZKBlockData.GetBuddies())
				if excluded := len(consensus.PeerList.MainPeers) - len(committee); excluded > 0 {
					logger().Info(processCtx, "Reputation: not classifying main peers that were not on the block's buddy list",
						ion.Int64("block_number", int64(consensus.ZKBlockData.GetZKBlock().BlockNumber)),
						ion.Int("main_peers", len(consensus.PeerList.MainPeers)),
						ion.Int("classified", len(committee)),
						ion.Int("excluded", excluded),
						ion.String("function", "Consensus.ProcessVoteCollection.reputation"))
				}
			} else {
				committee = make([]string, 0, len(consensus.PeerList.MainPeers))
				for _, p := range consensus.PeerList.MainPeers {
					committee = append(committee, p.String())
				}
			}
			// Members cut short by the stop at quorum (result_quorum_grace)
			// were not absent: their read was cancelled. Do not classify them.
			if kept, cut := consensus.cutShortExcluded(committee); cut > 0 {
				committee = kept
				logger().Info(processCtx, "Reputation: not classifying committee members cut short by the stop at quorum",
					ion.Int64("block_number", int64(consensus.ZKBlockData.GetZKBlock().BlockNumber)),
					ion.Int("cut_short", cut),
					ion.String("function", "Consensus.ProcessVoteCollection.reputation"))
			}
			events := reputation.ObserveRound(
				consensus.ZKBlockData.GetZKBlock().BlockNumber,
				consensus.ZKBlockData.GetZKBlock().BlockHash.Hex(),
				committee, votes, consensusReached)

			// D-61: feed the sequencer's own recent round outcome into the
			// push-suspend guard. When the sequencer's rounds are failing (its
			// fault — stale snapshot, building on a block the fleet lacks), the
			// reputation push is suspended so a sequencer-caused fleet-wide dip
			// is not written to the seed as everyone's selection weight.
			reputation.DefaultRoundHealth.Record(consensusReached)

			// Surface reputation to Telegram. Only OBJECTIVE faults alert: a
			// selected committee member that returned no vote (Absent), a bad
			// signature, or a provable equivocation — each with the peer's new
			// score. Dissent is never a fault (zero delta) so it never alerts,
			// and a clean round sends nothing (keeps the channel quiet). This is
			// observe-only reporting: it changes no consensus or selection state.
			var repFaults []string
			repSeverity := Alerts.SeverityWarning
			for _, id := range committee {
				switch events[id] {
				case reputation.Absent, reputation.BadSignature, reputation.Equivocation:
					repFaults = append(repFaults, fmt.Sprintf("%s: %s (score %.3f)", id, events[id], reputation.Default.Score(id)))
					if events[id] == reputation.Equivocation {
						repSeverity = Alerts.SeverityError
					}
				}
			}
			if len(repFaults) > 0 {
				blkNum := consensus.ZKBlockData.GetZKBlock().BlockNumber
				blkHash := consensus.ZKBlockData.GetZKBlock().BlockHash.Hex()
				Alerts.NewAlertBuilder(processCtx).
					AlertName("Consensus: Validator Reputation Fault").
					Status(repSeverity).
					Severity(repSeverity).
					Description(fmt.Sprintf("Committee reputation fault(s) at block %d: %s", blkNum, strings.Join(repFaults, "; "))).
					Label("block_number", fmt.Sprintf("%d", blkNum)).
					Label("block_hash", blkHash).
					Label("committee_size", fmt.Sprintf("%d", len(committee))).
					Send()
			}
		}

		// Step 3: Broadcast and process block (state-changing operation)
		broadcastCtx, broadcastSpan := tracer.Start(processCtx, "Consensus.ProcessVoteCollection.broadcastAndProcess")
		broadcastStartTime := time.Now().UTC()
		blockNumber := consensus.ZKBlockData.GetZKBlock().BlockNumber
		blockHash := consensus.ZKBlockData.GetZKBlock().BlockHash.Hex()
		if err := consensus.BroadcastAndProcessBlock(broadcastCtx, blsResults, consensusReached); err != nil {
			broadcastSpan.RecordError(err)
			broadcastSpan.SetAttributes(attribute.String("status", "failed"))
			broadcastDuration := time.Since(broadcastStartTime).Seconds()
			broadcastSpan.SetAttributes(attribute.Float64("duration", broadcastDuration))
			logger().Error(broadcastCtx, "Failed to broadcast or process block locally",
				err,
				ion.Int64("block_number", int64(blockNumber)),
				ion.String("block_hash", blockHash),
				ion.Bool("consensus_reached", consensusReached),
				ion.Float64("duration", broadcastDuration),
				ion.String("function", "Consensus.ProcessVoteCollection.broadcastAndProcess"))
			broadcastSpan.End()
			return nil
		}
		broadcastDuration := time.Since(broadcastStartTime).Seconds()
		broadcastSpan.SetAttributes(
			attribute.Float64("duration", broadcastDuration),
			attribute.String("status", "success"),
		)
		logger().Info(broadcastCtx, "Broadcast and process block completed",
			ion.Int64("block_number", int64(blockNumber)),
			ion.String("block_hash", blockHash),
			ion.Bool("consensus_reached", consensusReached),
			ion.Float64("duration", broadcastDuration),
			ion.String("function", "Consensus.ProcessVoteCollection.broadcastAndProcess"))
		broadcastSpan.End()

		processDuration := time.Since(startTime).Seconds()
		processSpan.SetAttributes(
			attribute.Float64("duration", processDuration),
			attribute.String("status", "success"),
		)
		return nil
	})

	totalDuration := time.Since(startTime).Seconds()
	span.SetAttributes(
		attribute.Float64("duration", totalDuration),
		attribute.String("status", "success"),
	)
	logger().Info(trace_ctx, "Vote collection processing initiated",
		ion.Float64("duration", totalDuration),
		ion.String("function", "Consensus.ProcessVoteCollection"))
	return nil
}

// committeePeerIDsForRound returns the peers whose signed vote RESULT the
// sequencer requests: the round's committee and nobody else.
//
// CONSENSUS DESIGN: every eligible validator VOTES (the vote trigger reaches the
// whole voter set); only the seated committee (buddies) AGGREGATES — each buddy
// tallies every validator vote it holds and returns its own block-bound BLS
// signature over that tally. Those signatures form the persisted
// CommitteeCertificate, which is also the reward source (PrevBlockCertSigners ->
// FeeRecipients). So results must be requested from the committee only.
//
// This replaces voterPeerIDsForBlock, which also queried "any peer whose vote is
// in the CRDT". Once all validators vote again, that would ask non-committee
// voters for results, put their signatures into the certificate and pay them a
// committee reward. (VerifyCertificateForRound already counted only seated
// members toward 2f+1, so the decision was unaffected — the certificate and the
// reward were not.)
//
// Source: the committee carried in the round's ConsensusMessage (Buddies) — the
// list the vote trigger and SetZKBlockData used, i.e. the seated set under
// committee_v2. Falls back to the listener's committee list when the message
// carries none. selfID is excluded.
func committeePeerIDsForRound(cm *PubSubMessages.ConsensusMessage, listenerNode *PubSubMessages.BuddyNode, selfID peer.ID) []peer.ID {
	seen := make(map[peer.ID]bool)
	var result []peer.ID
	add := func(id peer.ID) {
		if id == "" || id == selfID || seen[id] {
			return
		}
		seen[id] = true
		result = append(result, id)
	}
	if cm != nil {
		for _, b := range cm.GetBuddies() {
			add(b.PeerID)
		}
	}
	if len(result) == 0 && listenerNode != nil {
		for _, id := range listenerNode.BuddyNodes.Buddies_Nodes {
			add(id)
		}
	}
	return result
}

// CollectVoteResultsFromBuddies collects vote aggregation results from all buddy nodes
// Returns BLS results from buddy nodes
func (consensus *Consensus) CollectVoteResultsFromBuddies(listenerNode *PubSubMessages.BuddyNode) []BLS_Signer.BLSresponse {
	logger_ctx := context.Background()
	tracer := logger().Tracer("Consensus")
	trace_ctx, span := tracer.Start(logger_ctx, "Consensus.CollectVoteResultsFromBuddies")
	defer span.End()

	startTime := time.Now().UTC()
	span.SetAttributes(attribute.Int("buddy_nodes_count", len(listenerNode.BuddyNodes.Buddies_Nodes)))

	if common.LocalGRO == nil {
		var err error
		common.LocalGRO, err = common.InitializeGRO(GRO.SequencerConsensusLocal)
		if err != nil {
			span.RecordError(err)
			span.SetAttributes(attribute.String("status", "gro_init_failed"))
			logger().Error(trace_ctx, "Failed to initialize local gro",
				err,
				ion.String("function", "Consensus.CollectVoteResultsFromBuddies"))
			return nil
		}
	}

	// Committee only: buddies aggregate and sign; other validators vote but
	// are never asked for a result (see committeePeerIDsForRound).
	blockHash := consensus.ZKBlockData.GetZKBlock().BlockHash.Hex()
	selfID := consensus.Host.ID()
	buddySet := committeePeerIDsForRound(consensus.ZKBlockData, listenerNode, selfID)

	logger().Info(trace_ctx, "Requesting vote aggregation results from buddy nodes",
		ion.Int("buddy_nodes", len(buddySet)),
		ion.Int("committee_peers", len(listenerNode.BuddyNodes.Buddies_Nodes)),
		ion.String("block_hash", blockHash),
		ion.String("function", "Consensus.CollectVoteResultsFromBuddies"))

	wg, err := common.LocalGRO.NewFunctionWaitGroup(trace_ctx, GRO.SequencerVoteCollectionWaitGroup)
	if err != nil {
		span.RecordError(err)
		span.SetAttributes(attribute.String("status", "waitgroup_creation_failed"))
		logger().Error(trace_ctx, "Failed to create function wait group",
			err,
			ion.String("function", "Consensus.CollectVoteResultsFromBuddies"))
		return nil
	}

	var blsResultsMu sync.Mutex
	blsResults := make([]BLS_Signer.BLSresponse, 0, committeeSize())

	// W3: stop at quorum (consensus.result_quorum_grace > 0) instead of
	// waiting for every member's answer or its 45 s timeout.
	if grace := resultQuorumGrace(); grace > 0 {
		blsResults = consensus.collectUntilCertified(trace_ctx, buddySet, grace)
		consensus.markRoundStep(metrics.StepLastResult)
		logger().Info(trace_ctx, "Collected vote results from buddy nodes (stopped at quorum)",
			ion.Int("bls_results", len(blsResults)),
			ion.Int("committee_peers", len(buddySet)),
			ion.Float64("duration", time.Since(startTime).Seconds()),
			ion.String("function", "Consensus.CollectVoteResultsFromBuddies"))
		return blsResults
	}

	for _, buddyID := range buddySet {
		common.LocalGRO.Go(GRO.SequencerVoteCollectionThread, func(ctx context.Context) error {
			blsResult := consensus.requestVoteResultFromBuddy(buddyID)
			// The response's PeerID is self-reported. It becomes the certificate
			// entry and, through PrevBlockCertSigners, the reward recipient — so a
			// committee member must not be able to answer under another peer's
			// identity. Keep only answers that name the peer we actually asked.
			if blsResult != nil && blsResult.PeerID != buddyID.String() {
				logger().Warn(trace_ctx, "Dropping vote result whose PeerID does not match the queried committee member",
					ion.String("queried", buddyID.String()),
					ion.String("claimed", blsResult.PeerID),
					ion.String("function", "Consensus.CollectVoteResultsFromBuddies"))
				blsResult = nil
			}
			if blsResult != nil {
				blsResultsMu.Lock()
				blsResults = append(blsResults, *blsResult)
				blsResultsMu.Unlock()
			}
			return nil
		}, local.AddToWaitGroup(GRO.SequencerVoteCollectionWaitGroup))
	}

	wg.Wait()
	consensus.markRoundStep(metrics.StepLastResult)
	duration := time.Since(startTime).Seconds()
	span.SetAttributes(
		attribute.Int("bls_results_count", len(blsResults)),
		attribute.Float64("duration", duration),
		attribute.String("status", "success"),
	)
	logger().Info(trace_ctx, "Collected vote results from all buddy nodes",
		ion.Int("bls_results", len(blsResults)),
		ion.Float64("duration", duration),
		ion.String("function", "Consensus.CollectVoteResultsFromBuddies"))
	return blsResults
}

// requestVoteResultFromBuddy requests vote result from a single buddy node
// Returns BLS response if successful, nil otherwise
func (consensus *Consensus) requestVoteResultFromBuddy(peerID peer.ID) *BLS_Signer.BLSresponse {
	return consensus.requestVoteResultFromBuddyCtx(context.Background(), peerID)
}

// requestVoteResultFromBuddyCtx is requestVoteResultFromBuddy whose read ends
// early, with outcome cancelled, when ctx is cancelled (result collection
// stopped at quorum, consensus.result_quorum_grace).
func (consensus *Consensus) requestVoteResultFromBuddyCtx(ctx context.Context, peerID peer.ID) (result *BLS_Signer.BLSresponse) {
	logger_ctx := context.Background()
	tracer := logger().Tracer("Consensus")
	trace_ctx, span := tracer.Start(logger_ctx, "Consensus.requestVoteResultFromBuddy")
	defer span.End()

	startTime := time.Now().UTC()
	// Round timing (W1): one observation per member. A failure to open or
	// write the stream is an error; the read sets timeout or error itself.
	outcome := metrics.ResultError
	defer func() {
		if result != nil {
			outcome = metrics.ResultOK
		}
		consensus.timing.NoteResult(peerID.String(), outcome, time.Since(startTime))
	}()
	span.SetAttributes(attribute.String("peer_id", peerID.String()))
	blockHash := consensus.ZKBlockData.GetZKBlock().BlockHash.String()
	span.SetAttributes(attribute.String("block_hash", blockHash))

	logger().Info(trace_ctx, "Requesting vote result from buddy node",
		ion.String("peer_id", peerID.String()),
		ion.String("block_hash", blockHash),
		ion.String("function", "Consensus.requestVoteResultFromBuddy"))

	stream, err := consensus.Host.NewStream(trace_ctx, peerID, config.SubmitMessageProtocol)
	if err != nil {
		span.RecordError(err)
		span.SetAttributes(attribute.String("status", "stream_failed"))
		logger().Error(trace_ctx, "Failed to open stream to peer",
			err,
			ion.String("peer_id", peerID.String()),
			ion.String("function", "Consensus.requestVoteResultFromBuddy"))
		return nil
	}
	defer stream.Close()

	// Build request message
	reqAck := PubSubMessages.NewACKBuilder().True_ACK_Message(consensus.Host.ID(), config.Type_VoteResult)
	// NOTE: use interface{} values so block_number is emitted as a JSON NUMBER.
	// The buddy unmarshals it into `BlockNumber uint64`; sending it as a string
	// (the earlier map[string]string form) makes the buddy's json.Unmarshal fail
	// ("cannot unmarshal string into uint64"), so it rejects the whole request and
	// never signs — which halts consensus.
	requestPayload := map[string]interface{}{
		"block_hash": blockHash,
		// The block height the buddy must bind its vote to (v3 domain). A buddy
		// that receives it signs v3; an older one that ignores it signs v2 (still
		// accepted during rollout).
		"block_number": consensus.ZKBlockData.GetZKBlock().BlockNumber,
		// The consensus-fields digest the buddy must ALSO bind its vote to (v4
		// domain). Present => the buddy signs v4 (block hash + consensus hash), so
		// its certificate signature attests to Slot/Period/PrevAggCert/FeeRecipients
		// too. Empty (pre-consensus-binding block) => the buddy signs v3. Verifiers
		// try v4 then fall back to v3, so an older buddy that ignores it is fine.
		"consensus_hash": consensus.ZKBlockData.GetZKBlock().ConsensusHashHex(),
	}
	// Committee locking rule: the vote result is a PREPARE, justified above
	// period 0 by the stored timeout certificate of the period before.
	if blk := consensus.ZKBlockData.GetZKBlock(); messaging.LockingActive(blk.BlockNumber) {
		requestPayload["phase"] = MessagePassing.PhasePrepare
		if blk.Period > 0 {
			if tc, terr := loadLockingTC(blk.BlockNumber, blk.Period-1); terr == nil && tc != nil {
				requestPayload["tc"] = tc
			}
		}
	}
	requestPayloadBytes, err := json.Marshal(requestPayload)
	if err != nil {
		span.RecordError(err)
		span.SetAttributes(attribute.String("status", "marshal_payload_failed"))
		logger().Error(trace_ctx, "Failed to marshal request payload",
			err,
			ion.String("peer_id", peerID.String()),
			ion.String("function", "Consensus.requestVoteResultFromBuddy"))
		return nil
	}

	reqMsg := PubSubMessages.NewMessageBuilder(nil).
		SetSender(consensus.Host.ID()).
		SetMessage(string(requestPayloadBytes)).
		SetTimestamp(time.Now().UTC().Unix()).
		SetACK(reqAck)

	reqData, err := json.Marshal(reqMsg)
	if err != nil {
		span.RecordError(err)
		span.SetAttributes(attribute.String("status", "marshal_message_failed"))
		logger().Error(trace_ctx, "Failed to marshal request message",
			err,
			ion.String("peer_id", peerID.String()),
			ion.String("function", "Consensus.requestVoteResultFromBuddy"))
		return nil
	}

	if _, err := stream.Write([]byte(string(reqData) + string(rune(config.Delimiter)))); err != nil {
		span.RecordError(err)
		span.SetAttributes(attribute.String("status", "write_failed"))
		logger().Error(trace_ctx, "Failed to write request to peer",
			err,
			ion.String("peer_id", peerID.String()),
			ion.String("function", "Consensus.requestVoteResultFromBuddy"))
		return nil
	}

	logger().Info(trace_ctx, "Sent vote result request to peer",
		ion.String("peer_id", peerID.String()),
		ion.String("function", "Consensus.requestVoteResultFromBuddy"))

	// Read response with timeout
	response, readResult := consensus.readVoteResultResponseOutcomeCtx(ctx, stream, peerID)
	outcome = readResult
	if response == "" {
		span.SetAttributes(attribute.String("status", "no_response"))
		duration := time.Since(startTime).Seconds()
		span.SetAttributes(attribute.Float64("duration", duration))
		logger().Warn(trace_ctx, "No response received from peer",
			ion.String("peer_id", peerID.String()),
			ion.Float64("duration", duration),
			ion.String("function", "Consensus.requestVoteResultFromBuddy"))
		return nil
	}

	// Parse response and extract BLS result. An answer without a usable
	// result (a refusal, or one that does not parse) counts as refused.
	outcome = metrics.ResultRefused
	result = consensus.parseVoteResultResponse(response, peerID)
	if result != nil {
		duration := time.Since(startTime).Seconds()
		span.SetAttributes(
			attribute.Float64("duration", duration),
			attribute.String("status", "success"),
			attribute.Bool("bls_result_received", true),
		)
		logger().Info(trace_ctx, "Successfully received vote result from peer",
			ion.String("peer_id", peerID.String()),
			ion.Bool("bls_agree", result.Agree),
			ion.Float64("duration", duration),
			ion.String("function", "Consensus.requestVoteResultFromBuddy"))
	} else {
		duration := time.Since(startTime).Seconds()
		span.SetAttributes(
			attribute.Float64("duration", duration),
			attribute.String("status", "parse_failed"),
		)
		logger().Warn(trace_ctx, "Failed to parse vote result response",
			ion.String("peer_id", peerID.String()),
			ion.Float64("duration", duration),
			ion.String("function", "Consensus.requestVoteResultFromBuddy"))
	}
	return result
}

// readVoteResultResponse reads vote result response from stream with timeout
func (consensus *Consensus) readVoteResultResponse(stream network.Stream, peerID peer.ID) string {
	resp, _ := consensus.readVoteResultResponseOutcome(stream, peerID)
	return resp
}

// readVoteResultResponseOutcome is readVoteResultResponse that also says how
// the read ended: metrics.ResultOK when a response was read (parsed later),
// metrics.ResultTimeout or metrics.ResultError when none was.
func (consensus *Consensus) readVoteResultResponseOutcome(stream network.Stream, peerID peer.ID) (string, string) {
	return consensus.readVoteResultResponseOutcomeCtx(context.Background(), stream, peerID)
}

// readVoteResultResponseOutcomeCtx is readVoteResultResponseOutcome that also
// returns, with metrics.ResultCancelled, when ctx is cancelled.
func (consensus *Consensus) readVoteResultResponseOutcomeCtx(ctx context.Context, stream network.Stream, peerID peer.ID) (string, string) {
	logger_ctx := context.Background()
	tracer := logger().Tracer("Consensus")
	trace_ctx, span := tracer.Start(logger_ctx, "Consensus.readVoteResultResponse")
	defer span.End()

	startTime := time.Now().UTC()
	span.SetAttributes(attribute.String("peer_id", peerID.String()))

	if common.LocalGRO == nil {
		var err error
		common.LocalGRO, err = common.InitializeGRO(GRO.SequencerConsensusLocal)
		if err != nil {
			span.RecordError(err)
			span.SetAttributes(attribute.String("status", "gro_init_failed"))
			logger().Error(trace_ctx, "Failed to initialize local gro",
				err,
				ion.String("function", "Consensus.readVoteResultResponse"))
			return "", metrics.ResultError
		}
	}
	responseCh := make(chan string, 1)
	errCh := make(chan error, 1)
	common.LocalGRO.Go(GRO.SequencerVoteCollectionThread, func(ctx context.Context) error {
		// Bounded size, and a read deadline matching the wait below so this
		// goroutine ends when the wait does instead of blocking on a silent peer.
		raw, err := streamread.Frame(stream, config.Delimiter, streamread.DefaultMaxBytes, 45*time.Second)
		response := string(raw)
		if err != nil {
			errCh <- err
			return err
		}
		responseCh <- response
		return nil
	})

	select {
	case resp := <-responseCh:
		// ReadString includes the delimiter byte in the returned string.
		// Strip it so parseVoteResultResponse receives clean JSON.
		resp = strings.TrimRight(resp, string(rune(config.Delimiter)))
		duration := time.Since(startTime).Seconds()
		span.SetAttributes(
			attribute.Int("response_size_bytes", len(resp)),
			attribute.Float64("duration", duration),
			attribute.String("status", "success"),
		)
		logger().Info(trace_ctx, "Successfully read vote result response",
			ion.String("peer_id", peerID.String()),
			ion.Int("response_size_bytes", len(resp)),
			ion.Float64("duration", duration),
			ion.String("function", "Consensus.readVoteResultResponse"))
		return resp, metrics.ResultOK
	case err := <-errCh:
		span.RecordError(err)
		span.SetAttributes(attribute.String("status", "read_failed"))
		duration := time.Since(startTime).Seconds()
		span.SetAttributes(attribute.Float64("duration", duration))
		logger().Warn(trace_ctx, "Failed to read response from peer",
			ion.Err(err),
			ion.String("peer_id", peerID.String()),
			ion.Float64("duration", duration),
			ion.String("function", "Consensus.readVoteResultResponse"))
		return "", readOutcome(err)
	case <-ctx.Done():
		span.SetAttributes(attribute.String("status", "cancelled"))
		return "", metrics.ResultCancelled
	case <-time.After(45 * time.Second):
		err := fmt.Errorf("timeout waiting for response")
		span.RecordError(err)
		span.SetAttributes(attribute.String("status", "timeout"))
		duration := time.Since(startTime).Seconds()
		span.SetAttributes(attribute.Float64("duration", duration))
		logger().Warn(trace_ctx, "Timeout waiting for response from peer",
			ion.String("peer_id", peerID.String()),
			ion.Float64("timeout_seconds", 45.0),
			ion.Float64("duration", duration),
			ion.String("function", "Consensus.readVoteResultResponse"))
		return "", metrics.ResultTimeout
	}
}

// parseVoteResultResponse parses vote result response and extracts BLS result
// noteRoundRefusal records a buddy's refusal to sign this round (roundlock R1
// or R2). Such a refusal is a raw error object carrying highest_period, the
// highest period the buddy has signed at this height; the proposer's period
// counter uses those reports when the round fails (R3). Anything else is
// ignored. peerID is the authenticated remote of the response stream.
func (consensus *Consensus) noteRoundRefusal(response string, peerID peer.ID) {
	var refusal struct {
		HighestPeriod *uint64 `json:"highest_period"`
	}
	if err := json.Unmarshal([]byte(response), &refusal); err != nil || refusal.HighestPeriod == nil {
		return
	}
	if consensus.ZKBlockData == nil || consensus.ZKBlockData.GetZKBlock() == nil {
		return
	}
	messaging.DefaultProposerPeriods.NoteRefusal(
		consensus.ZKBlockData.GetZKBlock().BlockNumber, peerID.String(), *refusal.HighestPeriod)
}

func (consensus *Consensus) parseVoteResultResponse(response string, peerID peer.ID) *BLS_Signer.BLSresponse {
	logger_ctx := context.Background()
	tracer := logger().Tracer("Consensus")
	trace_ctx, span := tracer.Start(logger_ctx, "Consensus.parseVoteResultResponse")
	defer span.End()

	startTime := time.Now().UTC()
	span.SetAttributes(
		attribute.String("peer_id", peerID.String()),
		attribute.Int("response_size_bytes", len(response)),
	)

	logger().Info(trace_ctx, "Parsing vote result response",
		ion.String("peer_id", peerID.String()),
		ion.String("function", "Consensus.parseVoteResultResponse"))

	consensus.noteRoundRefusal(response, peerID)

	responseMsg := PubSubMessages.NewMessageBuilder(nil).DeferenceMessage(response)
	if responseMsg == nil {
		span.SetAttributes(attribute.String("status", "parse_failed"), attribute.String("reason", "response_msg_nil"))
		logger().Warn(trace_ctx, "Failed to deference message",
			ion.String("peer_id", peerID.String()),
			ion.String("function", "Consensus.parseVoteResultResponse"))
		return nil
	}

	// Empty Message means the buddy sent an error response (no votes in CRDT,
	// init failure, etc.). Log at WARN — not an unexpected condition.
	if responseMsg.Message == "" {
		span.SetAttributes(attribute.String("status", "empty_message"))
		logger().Warn(trace_ctx, "Buddy returned empty message (likely error response — no votes in CRDT)",
			ion.String("peer_id", peerID.String()),
			ion.String("function", "Consensus.parseVoteResultResponse"))
		return nil
	}

	var resultData map[string]interface{}
	if err := json.Unmarshal([]byte(responseMsg.Message), &resultData); err != nil {
		span.RecordError(err)
		span.SetAttributes(attribute.String("status", "unmarshal_failed"))
		logger().Error(trace_ctx, "Failed to unmarshal response message",
			err,
			ion.String("peer_id", peerID.String()),
			ion.String("function", "Consensus.parseVoteResultResponse"))
		return nil
	}

	// The buddy's highest recorded period at this height (vote or signing
	// ledger), so a failed round can resume above it (ProposerPeriods).
	if hp, ok := resultData["highest_period"].(float64); ok && hp >= 0 &&
		consensus.ZKBlockData != nil && consensus.ZKBlockData.GetZKBlock() != nil {
		messaging.DefaultProposerPeriods.NoteRefusal(
			consensus.ZKBlockData.GetZKBlock().BlockNumber, peerID.String(), uint64(hp))
	}

	// Extract and store numeric vote
	if result, ok := resultData["result"].(float64); ok {
		Maps.StoreVoteResult(peerID.String(), int8(result))
		span.SetAttributes(attribute.Int64("vote_result", int64(result)))
		logger().Info(trace_ctx, "Received vote result from peer",
			ion.String("peer_id", peerID.String()),
			ion.Int64("vote_result", int64(result)),
			ion.String("function", "Consensus.parseVoteResultResponse"))
	}

	// Extract rejection reasons if present (peerID → reason for peers that voted -1)
	rejectionReasons := make(map[string]string)
	if rrAny, ok := resultData["rejection_reasons"].(map[string]interface{}); ok {
		for k, v := range rrAny {
			if s, ok := v.(string); ok {
				rejectionReasons[k] = s
			}
		}
	}

	// Extract BLS if present
	if blsAny, ok := resultData["bls"].(map[string]interface{}); ok {
		sig := ""
		if v, ok := blsAny["Signature"].(string); ok {
			sig = v
		}
		agree := false
		if v, ok := blsAny["Agree"].(bool); ok {
			agree = v
		}
		pub := ""
		if v, ok := blsAny["PubKey"].(string); ok {
			pub = v
		}
		pid := ""
		if v, ok := blsAny["PeerID"].(string); ok {
			pid = v
		}

		span.SetAttributes(
			attribute.Bool("bls_present", true),
			attribute.Bool("bls_agree", agree),
			attribute.Int("pubkey_length", len(pub)),
			attribute.Int("signature_length", len(sig)),
		)

		duration := time.Since(startTime).Seconds()
		span.SetAttributes(
			attribute.Float64("duration", duration),
			attribute.String("status", "success"),
		)
		logger().Info(trace_ctx, "BLS result extracted from response",
			ion.String("peer_id", peerID.String()),
			ion.String("bls_peer_id", pid),
			ion.Bool("bls_agree", agree),
			ion.Int("pubkey_length", len(pub)),
			ion.Int("signature_length", len(sig)),
			ion.Float64("duration", duration),
			ion.String("function", "Consensus.parseVoteResultResponse"))

		return BLS_Signer.NewBLSresponseBuilder(nil).
			SetSignature(sig).
			SetAgree(agree).
			SetPubKey(pub).
			SetPeerID(pid).
			SetRejectionReasons(rejectionReasons).
			Build()
	}

	duration := time.Since(startTime).Seconds()
	span.SetAttributes(
		attribute.Float64("duration", duration),
		attribute.String("status", "no_bls_data"),
	)
	// DIAGNOSTIC: dump exactly what the buddy sent so we can
	// see WHY there is no usable "bls" object — the inner message, the outer
	// envelope, and the top-level keys actually present.
	keys := make([]string, 0, len(resultData))
	for k := range resultData {
		keys = append(keys, k)
	}
	blsType := "absent"
	if v, ok := resultData["bls"]; ok {
		blsType = fmt.Sprintf("%T", v)
	}
	logger().Warn(trace_ctx, "No BLS data in response",
		ion.String("peer_id", peerID.String()),
		ion.Float64("duration", duration),
		ion.String("result_keys", strings.Join(keys, ",")),
		ion.String("bls_field_type", blsType),
		ion.String("raw_inner_message", responseMsg.Message),
		ion.String("raw_envelope", response),
		ion.String("function", "Consensus.parseVoteResultResponse"))
	return nil
}

// VerifyConsensusWithBLS verifies BLS signatures and determines if consensus was reached
// Returns true if consensus reached (majority agree), false otherwise
// compactRejectionReasons renders per-buddy rejection reasons as a single short
// line: "…<peer6>: reason; …<peer6>: reason" (peer id shortened to its last 6
// chars), so alerts stay readable instead of dumping a multi-line block.
func compactRejectionReasons(m map[string]string) string {
	if len(m) == 0 {
		return ""
	}
	parts := make([]string, 0, len(m))
	for peerID, reason := range m {
		short := peerID
		if len(short) > 6 {
			short = "…" + short[len(short)-6:]
		}
		parts = append(parts, short+": "+reason)
	}
	sort.Strings(parts)
	out := strings.Join(parts, "; ")
	if len(out) > 300 {
		out = out[:297] + "…"
	}
	return out
}

func (consensus *Consensus) VerifyConsensusWithBLS(blsResults []BLS_Signer.BLSresponse) bool {
	logger_ctx := context.Background()
	tracer := logger().Tracer("Consensus")
	trace_ctx, span := tracer.Start(logger_ctx, "Consensus.VerifyConsensusWithBLS")
	defer span.End()

	startTime := time.Now().UTC()
	span.SetAttributes(attribute.Int("bls_results_count", len(blsResults)))

	// Context for the alerts
	alert_ctx := trace_ctx

	logger().Info(trace_ctx, "Verifying consensus with BLS signatures",
		ion.Int("bls_results_count", len(blsResults)),
		ion.String("function", "Consensus.VerifyConsensusWithBLS"))

	if len(blsResults) == 0 {
		err := fmt.Errorf("no BLS results collected - cannot verify consensus")
		span.RecordError(err)
		span.SetAttributes(attribute.String("status", "no_results"))
		logger().Warn(trace_ctx, "No BLS results collected, skipping block processing",
			ion.String("function", "Consensus.VerifyConsensusWithBLS"))
		// Don't clobber a specific reason already recorded this round. At a
		// locked height lockingCommitRound sets "no prepare certificate" (plus
		// the verify error) and returns no commits, landing here; that reason
		// must reach the orchestrator, not this generic one. (#2)
		consensus.setFailReasonIfUnset(metrics.ReasonNoResults)
		consensus.setRejectSummaryIfUnset("no BLS votes collected from committee (buddies returned no signature)", "check buddy logs: request rejected / parse error / abstain / signing failure")
		return false
	}

	validYes := 0
	validTotal := 0
	var votedPeers []string // Track peer IDs with their votes

	// Merge rejection reasons from all buddy responses (each buddy reports all peers)
	mergedRejectionReasons := make(map[string]string)
	for _, r := range blsResults {
		for peerID, reason := range r.RejectionReasons {
			if _, exists := mergedRejectionReasons[peerID]; !exists {
				mergedRejectionReasons[peerID] = reason
			}
		}
	}

	// Block hash + height this round's votes must be bound to, plus the round
	// context the committee is seated from. All three come from the same block,
	// so the sequencer and every verifier derive the same committee.
	blockHashHex := ""
	consensusHashHex := ""
	var blockHeight uint64
	var roundCtx messaging.RoundContext
	if consensus.ZKBlockData != nil && consensus.ZKBlockData.GetZKBlock() != nil {
		blk := consensus.ZKBlockData.GetZKBlock()
		rc := messaging.RoundContextForBlock(blk)
		blockHashHex = blk.BlockHash.Hex()
		consensusHashHex = blk.ConsensusHashHex()
		blockHeight = blk.BlockNumber
		roundCtx = rc
	}

	for _, r := range blsResults {
		vote := int8(-1)
		if r.Agree {
			vote = 1
		}

		// Prefer block-bound verification. A legacy (unbound) "vote:<v>"
		// signature is detected separately so we can alert on it.
		// At a locked height (consensus.locking_from_height) the responses are
		// COMMIT signatures; messaging.VerifyCertResponse picks the domain.
		blockBoundOK := blockHashHex != "" && messaging.VerifyCertResponse(r, BLS_Signer.DomainChainID(), blockHeight, blockHashHex, consensusHashHex, vote) == nil
		legacyOK := false
		if !blockBoundOK && !messaging.LockingActive(blockHeight) {
			legacyOK = BLS_Verifier.Verify(r, vote) == nil
		}

		if !blockBoundOK && !legacyOK {
			span.RecordError(fmt.Errorf("bls verify failed for peer %s", r.PeerID))
			logger().Warn(trace_ctx, "BLS verification failed for peer",
				ion.String("peer_id", r.PeerID),
				ion.Int64("vote", int64(vote)),
				ion.String("function", "Consensus.VerifyConsensusWithBLS"))
			// Reputation (OBSERVE-ONLY): objective protocol fault — a vote
			// response whose BLS signature does not verify against either the
			// block-bound (v3) or legacy message. Mirrors the ObserveRound gate
			// at ProcessVoteCollection; never affects this function's return
			// value or the quorum count above. Kill switch: JMDN_REPUTATION_OBSERVE=0.
			//
			// D-60: do NOT charge a peer that is merely BEHIND. An abstain returns
			// an empty signature (r.Signature == ""), and a can't-validate reject
			// carries a sync/behind reason — neither is an objective fault, and
			// charging them created the reputation death-spiral of 2026-09-17.
			if reputation.Enabled &&
				reputation.ShouldChargeBadSignature(r.Signature != "", r.RejectionReasons[r.PeerID]) {
				reputation.Default.Observe(r.PeerID, reputation.BadSignature)
			}
			continue
		}

		if legacyOK {
			// Legacy unbound vote — not bound to a specific block. Alert to
			// Telegram with the offending peer ID.
			metrics.ConsensusLegacyVotesTotal.WithLabelValues(metrics.LegacyVoteSiteSequencer).Inc()
			logger().Warn(trace_ctx, "SECURITY: legacy (unbound) BLS vote received",
				ion.String("peer_id", r.PeerID),
				ion.String("block_hash", blockHashHex),
				ion.String("function", "Consensus.VerifyConsensusWithBLS"))
			Alerts.NewAlertBuilder(alert_ctx).
				AlertName(helper.Alert_Consensus_LegacyVoteReceived).
				Status(Alerts.AlertStatusError).
				Severity(Alerts.SeverityError).
				Label("peer_id", r.PeerID).
				Label("block_hash", blockHashHex).
				Description(fmt.Sprintf("Legacy (unbound) BLS vote from peer %s for block %s", r.PeerID, blockHashHex)).
				Send()
			if messaging.RejectLegacyVotes {
				continue // do not count legacy votes toward quorum
			}
		}

		// Committee membership: a vote from a key not in the authorized
		// registry is dropped and alerted with the offending peer ID.
		if messaging.EnforceCommitteeRegistry && !messaging.CommitteeKeyAuthorized(r.PeerID, r.PubKey) {
			logger().Warn(trace_ctx, "SECURITY: vote from unauthorized committee key",
				ion.String("peer_id", r.PeerID),
				ion.String("function", "Consensus.VerifyConsensusWithBLS"))
			Alerts.NewAlertBuilder(alert_ctx).
				AlertName(helper.Alert_Consensus_UnauthorizedVoteKey).
				Status(Alerts.AlertStatusError).
				Severity(Alerts.SeverityError).
				Label("peer_id", r.PeerID).
				Label("block_hash", blockHashHex).
				Description(fmt.Sprintf("Vote from unauthorized committee key: peer %s (block %s)", r.PeerID, blockHashHex)).
				Send()
			// Reputation (OBSERVE-ONLY): objective protocol fault — unauthorized
			// key, same "Invalid signature / unauthorized key" class as the BLS
			// verify failure above. Never affects the quorum decision.
			if reputation.Enabled {
				reputation.Default.Observe(r.PeerID, reputation.BadSignature)
			}
			continue
		}

		validTotal++
		peerLine := fmt.Sprintf("  - %s (vote: %d)", r.PeerID, vote)
		if vote == 1 {
			validYes++
		}
		votedPeers = append(votedPeers, peerLine)
	}

	// Append rejection reasons for peers that voted -1
	if len(mergedRejectionReasons) > 0 {
		votedPeers = append(votedPeers, "  Rejection details:")
		for peerID, reason := range mergedRejectionReasons {
			votedPeers = append(votedPeers, fmt.Sprintf("    • %s: %s", peerID, reason))
		}
	}

	span.SetAttributes(
		attribute.Int("valid_yes_votes", validYes),
		attribute.Int("valid_total_votes", validTotal),
	)

	if validTotal == 0 {
		err := fmt.Errorf("no valid BLS signatures - consensus failed")
		span.RecordError(err)
		span.SetAttributes(attribute.String("status", "no_valid_signatures"))
		duration := time.Since(startTime).Seconds()
		span.SetAttributes(attribute.Float64("duration", duration))
		msg := "❌ No valid BLS signatures - consensus failed, skipping block processing - No BLS results collected"
		logger().Error(trace_ctx, "No valid BLS signatures, consensus failed",
			err,
			ion.Float64("duration", duration),
			ion.String("function", "Consensus.VerifyConsensusWithBLS"))
		Alerts.NewAlertBuilder(alert_ctx).
			AlertName(helper.Alert_BFT_Consensus_NoBLSResultsCollected).
			Status(Alerts.AlertStatusError).
			Severity(Alerts.SeverityError).
			Description(msg).
			Send()
		consensus.setFailReason(metrics.ReasonInvalidSignatures)
		consensus.setRejectSummary(
			"every collected vote failed verification (bad signature / wrong domain / unauthorized committee key)",
			compactRejectionReasons(mergedRejectionReasons))
		return false
	}

	// Single verifier: the authoritative yes-count and threshold come from
	// the one shared verifier — no local quorum math. It fails closed on a
	// missing/failing committee source, de-duplicates by peer_id AND
	// bls_pub, and requires a Byzantine 2f+1 over the
	// authenticated committee size (never the old strict majority of the fixed
	// MaxMainPeers, and never a majority of whoever responded). The loop above
	// is retained only for per-vote alerting/observability.
	certRes, certErr := messaging.VerifyCertificateForRound(blsResults, blockHashHex, consensusHashHex, blockHeight, roundCtx)
	if certErr != nil {
		duration := time.Since(startTime).Seconds()
		span.SetAttributes(
			attribute.Float64("duration", duration),
			attribute.String("status", "committee_source_invalid"),
			attribute.Bool("consensus_reached", false),
		)
		logger().Error(trace_ctx, "refusing consensus (fail closed): committee source invalid",
			certErr,
			ion.String("function", "Consensus.VerifyConsensusWithBLS"))
		Alerts.NewAlertBuilder(alert_ctx).
			AlertName(helper.Alert_BFT_Consensus_Failed).
			Status(Alerts.AlertStatusError).
			Severity(Alerts.SeverityError).
			Description(fmt.Sprintf("Refusing consensus (fail closed): committee source invalid: %v", certErr)).
			Send()
		consensus.setFailReason(metrics.ReasonCommitteeSourceInvalid)
		consensus.setRejectSummary(fmt.Sprintf("committee source invalid (fail-closed): %v", certErr), "")
		return false
	}
	validYes = certRes.YesVotes
	needed := certRes.Threshold
	peerVotesStr := strings.Join(votedPeers, "\n")

	span.SetAttributes(
		attribute.Int("needed_votes", needed),
		attribute.Int("committee_size", certRes.CommitteeSize),
		attribute.String("peer_votes", peerVotesStr),
	)

	if certRes.Reached {
		duration := time.Since(startTime).Seconds()
		span.SetAttributes(
			attribute.Float64("duration", duration),
			attribute.String("status", "consensus_reached"),
			attribute.Bool("consensus_reached", true),
		)
		msg := fmt.Sprintf("✅ BFT Consensus Reached: %d/%d votes in favor (needed: %d)\nPeer votes:\n%s", validYes, validTotal, needed, peerVotesStr)
		logger().Info(trace_ctx, "BFT Consensus reached",
			ion.Int("yes_votes", validYes),
			ion.Int("total_votes", validTotal),
			ion.Int("needed_votes", needed),
			ion.String("peer_votes", peerVotesStr),
			ion.Float64("duration", duration),
			ion.String("function", "Consensus.VerifyConsensusWithBLS"))
		Alerts.NewAlertBuilder(alert_ctx).
			AlertName(helper.Alert_BFT_Consensus_Reached).
			Status(Alerts.AlertStatusInfo).
			Severity(Alerts.SeverityInfo).
			Description(msg).
			Send()
		return true
	}

	duration := time.Since(startTime).Seconds()
	span.SetAttributes(
		attribute.Float64("duration", duration),
		attribute.String("status", "consensus_failed"),
		attribute.Bool("consensus_reached", false),
	)
	msg := fmt.Sprintf("Consensus failed: %d/%d votes in favor (needed: %d) - skipping block processing\nPeer votes:\n%s", validYes, validTotal, needed, peerVotesStr)
	consensus.setFailReason(metrics.ReasonNoQuorum)
	consensus.setRejectSummary(
		fmt.Sprintf("insufficient yes votes: %d of %d valid, need %d (committee size %d)", validYes, validTotal, needed, certRes.CommitteeSize),
		compactRejectionReasons(mergedRejectionReasons))
	logger().Warn(trace_ctx, "Consensus failed",
		ion.Int("yes_votes", validYes),
		ion.Int("total_votes", validTotal),
		ion.Int("needed_votes", needed),
		ion.String("peer_votes", peerVotesStr),
		ion.Float64("duration", duration),
		ion.String("function", "Consensus.VerifyConsensusWithBLS"))
	Alerts.NewAlertBuilder(alert_ctx).
		AlertName(helper.Alert_BFT_Consensus_Failed).
		Status(Alerts.AlertStatusWarning).
		Severity(Alerts.SeverityWarning).
		Description(msg).
		Send()
	return false
}
