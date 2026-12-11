package Service

import (
	"bufio"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"gossipnode/AVC/BuddyNodes/MessagePassing/Structs"
	common "gossipnode/AVC/BuddyNodes/common"
	"gossipnode/DB_OPs"
	Publisher "gossipnode/Pubsub/Publish"
	Connector "gossipnode/Pubsub/Subscription"
	"gossipnode/config"
	GRO "gossipnode/config/GRO"
	AVCStruct "gossipnode/config/PubSubMessages"
	"gossipnode/internal/sequencerid"
	"gossipnode/l1finality"

	"github.com/JupiterMetaLabs/goroutine-orchestrator/manager/interfaces"
	"github.com/JupiterMetaLabs/ion"
	"github.com/libp2p/go-libp2p/core/peer"
	"go.opentelemetry.io/otel/trace"
)

var LocalGRO interfaces.LocalGoroutineManagerInterface

// Decision represents a BFT vote decision (avoid importing bft package)
type Decision string

const (
	Accept Decision = "ACCEPT"
	Reject Decision = "REJECT"
)

var (
	voteProcessingTriggered = false
	voteProcessingMutex     sync.Mutex
)

// BuddyInput represents buddy input data (avoid importing bft package)
type BuddyInput struct {
	ID        string
	Decision  Decision
	PublicKey []byte
}

// Result represents consensus result (avoid importing bft package)
type Result struct {
	Success       bool
	BlockAccepted bool
	Decision      Decision
}

// BFTMessageHandler defines the interface for BFT message handling
type BFTMessageHandler interface {
	HandleStartPubSub(msg *AVCStruct.GossipMessage) error
	HandleEndPubSub(msg *AVCStruct.GossipMessage) error
	HandlePrepareVote(msg *AVCStruct.GossipMessage) error
	HandleCommitVote(msg *AVCStruct.GossipMessage) error
	ProposeConsensus(ctx context.Context, round uint64, blockHash string, myBuddyID string, allBuddies []BuddyInput) (*Result, error)
}

// BFTAdapterFactory is a function type for creating BFT adapters
type BFTAdapterFactory func(
	ctx context.Context,
	pubSub *AVCStruct.GossipPubSub,
	channelName string,
) (BFTMessageHandler, error)

// SubscriptionService handles subscription-related operations
type SubscriptionService struct {
	pubSub         *AVCStruct.GossipPubSub
	bftAdapter     BFTMessageHandler
	myBuddyID      string
	adapterFactory BFTAdapterFactory
}

// NewSubscriptionService creates a new subscription service (BACKWARD COMPATIBLE)
func NewSubscriptionService(pubSub *AVCStruct.GossipPubSub, optionalParams ...interface{}) *SubscriptionService {
	service := &SubscriptionService{
		pubSub: pubSub,
	}

	// Parse optional parameters
	for _, param := range optionalParams {
		switch v := param.(type) {
		case string:
			service.myBuddyID = v
		case BFTAdapterFactory:
			service.adapterFactory = v
		}
	}

	// Set default buddy ID if not provided
	if service.myBuddyID == "" && pubSub != nil {
		service.myBuddyID = pubSub.Host.ID().String()
	}

	return service
}

// handleReceivedMessage processes received pubsub messages
//
//jmdn:hotpath
func (s *SubscriptionService) handleReceivedMessage(logger_ctx context.Context, msg *AVCStruct.GossipMessage) error {
	if LocalGRO == nil {
		var err error
		LocalGRO, err = common.InitializeGRO(GRO.CRDTSyncLocal)
		if err != nil {
			return errors.New("failed to initialize local gro: " + err.Error())
		}
	}

	logger().Debug(logger_ctx, "Processing received pubsub message",
		ion.String("topic", msg.Topic),
		ion.String("message_id", hex.EncodeToString([]byte(msg.ID))),
		ion.String("sender", msg.Sender.String()),
		ion.String("function", "SubscriptionService.handleReceivedMessage"))

	// Check if the message has valid data
	if msg.Data == nil {
		return errors.New("received message has no data")
	}
	logger().Debug(logger_ctx, "Message",
		ion.String("message", string(msg.Data.Message)),
		ion.String("function", "SubscriptionService.handleReceivedMessage"))

	// Attach ACK if missing
	if msg.Data.ACK == nil {
		logger().Error(logger_ctx,
			"Received message with nil ACK - attaching default ACK",
			nil,
			ion.String("function", "SubscriptionService.handleReceivedMessage"))

		// Detect if this is a vote message by checking the message content
		ackStage := config.Type_Publish
		if msg.Data.Message != "" {
			var voteData map[string]interface{}
			if err := json.Unmarshal([]byte(msg.Data.Message), &voteData); err == nil {
				if _, isVote := voteData["vote"]; isVote {
					ackStage = config.Type_SubmitVote
					logger().Debug(logger_ctx, "Detected vote message - setting ACK stage to Type_SubmitVote",
						ion.String("topic", config.PubSub_ConsensusChannel),
						ion.String("function", "SubscriptionService.handleReceivedMessage"))
				}
			}
		}

		// Create ACK with appropriate stage
		ack := AVCStruct.NewACKBuilder().
			True_ACK_Message(msg.Sender, ackStage)

		msg.Data.SetACK(ack)
	}

	// VERIFY_SUBSCRIPTION replies and this node's own echoes carry the same
	// stage as the sequencer's request but are only for the sequencer's
	// reply collector (VerificationService.VerifySubscriptions). Ignore them
	// silently here, before the sequencer check, so an honest round never
	// reaches the Warn below.
	if isVerifySubscriptionReplyOrEcho(s.pubSub.Host.ID(), msg) {
		return nil
	}

	// H5 (2026-10-22 audit): these control messages belong to the sequencer.
	if !sequencerControlAllowed(msg) {
		if h := sequencerControlDropHook.Load(); h != nil {
			(*h)(msg)
		}
		logger().Warn(logger_ctx, "Dropping sequencer-only control message not published by the sequencer",
			ion.String("stage", msg.Data.ACK.Stage),
			ion.String("sender", msg.Sender.String()),
			ion.String("function", "SubscriptionService.handleReceivedMessage"))
		return nil
	}

	// Process the message based on its type
	switch msg.Data.ACK.Stage {

	// ========== BFT CONSENSUS MESSAGES ==========
	case config.Type_BFTRequest:
		logger().Info(logger_ctx, "Processing BFT_REQUEST from pubsub", //hotpath:ok once per round
			ion.String("topic", config.PubSub_ConsensusChannel),
			ion.String("function", "SubscriptionService.handleReceivedMessage"))
		return s.handleBFTRequest(logger_ctx, msg)

	case config.Type_StartPubSub:
		logger().Info(logger_ctx, "Processing START_PUBSUB from pubsub", //hotpath:ok once per round
			ion.String("topic", config.PubSub_ConsensusChannel),
			ion.String("round_id", msg.Data.RoundID),
			ion.String("function", "SubscriptionService.handleReceivedMessage"))

		if s.bftAdapter != nil {
			return s.bftAdapter.HandleStartPubSub(msg)
		}
		return nil

	case config.Type_EndPubSub:
		logger().Info(logger_ctx, "Processing END_PUBSUB from pubsub", //hotpath:ok once per round
			ion.String("topic", config.PubSub_ConsensusChannel),
			ion.String("round_id", msg.Data.RoundID),
			ion.Bool("success", msg.Data.ConsensusSuccess),
			ion.String("function", "SubscriptionService.handleReceivedMessage"))

		// The consensus routing subscription is kept, not released. Since #333
		// the topic has one keyed routing handler per pubsub instance, which no
		// longer accumulates, so there is nothing to clean up per round; and
		// releasing it here would leave this validator deaf to consensus until
		// the next subscription request. Where no sequencer pin is enforced
		// (sequencerid.AuthorizeSender), any peer could send END_PUBSUB and do
		// that every round. The BFT adapter, if any, still gets the message.

		if s.bftAdapter != nil {
			return s.bftAdapter.HandleEndPubSub(msg)
		}
		return nil

	case config.Type_SubmitVote:
		logger().Debug(logger_ctx, "Processing SUBMIT_VOTE from pubsub",
			ion.String("topic", config.PubSub_ConsensusChannel),
			ion.String("round_id", msg.Data.RoundID),
			ion.String("phase", msg.Data.Phase),
			ion.String("function", "SubscriptionService.handleReceivedMessage"))

		// Check if this is our own vote to prevent self-loops
		globalVars := AVCStruct.NewGlobalVariables()
		listenerNode := globalVars.Get_ForListner()

		// D-26(a) CLOSED — this handler now keys on the AUTHENTICATED sender.
		//
		// msg.Sender is libp2p's msg.GetFrom() (Pubsub/Subscription/
		// SubscriberHelper.go:293, SubscriptionManager.go:257) — the identity
		// gossipsub authenticated for this delivery. msg.Data.Sender is a JSON
		// field the publisher fills in itself and is no longer read here.
		//
		// WHY A COMPARISON WAS NOT THE FIX. Rejecting on
		// msg.Data.Sender != msg.Sender was tried (617dd0e) and reverted:
		// handleSubmitVote used to republish a direct-stream vote to pubsub
		// under the RELAYER's identity, so the two disagreed on every honest
		// relay too and no guard at this layer could tell relay from
		// forgery. The fix was to remove the ambiguity instead of trying to
		// judge it: phase 1 made every voter publish its own vote
		// under its own identity, and phase 2 (this change) dropped that
		// republish and re-keyed here. There is now exactly one sender for a
		// vote, and it is authenticated by the transport.
		//
		// PRECONDITION THIS SHIPPED ON: every node runs phase 1. A node that
		// only sends via direct stream has no republisher any more, so its vote
		// reaches one peer and no one else — silently. This released as a
		// coordinated fleet-wide restart on that basis (operator-confirmed),
		// the same restart the v2 vote-CRDT read cutover already required.
		if listenerNode != nil && msg.Sender == listenerNode.PeerID {
			// Own vote arriving back via pubsub republication.
			// Skip BFT re-triggering (prevents infinite loops) but DO store
			// in CRDT — SubmitVote() already stores it, this is a no-op upsert
			// that keeps the CRDT consistent and doesn't cost anything.
			logger().Debug(logger_ctx, "Received own vote via pubsub — storing in CRDT, skipping BFT re-trigger",
				ion.String("topic", config.PubSub_ConsensusChannel),
				ion.String("vote_from", msg.Sender.String()),
				ion.String("function", "SubscriptionService.handleReceivedMessage"))
			// Fall through to CRDT storage below; early return removed intentionally.
		}

		logger().Debug(logger_ctx, "Received vote message via pubsub",
			ion.String("to_buddy_node", listenerNode.PeerID.String()),
			ion.String("topic", config.PubSub_ConsensusChannel),
			ion.String("message_id", hex.EncodeToString([]byte(msg.ID))),
			ion.String("sender", msg.Sender.String()),
			ion.String("vote_message", msg.Data.Message),
			ion.String("channel", msg.Topic),
			ion.String("function", "SubscriptionService.handleReceivedMessage"))

		// listenerNode was already retrieved above for self-loop check
		// G1 (legacy-CRDT gate cleanup): this used to also require
		// listenerNode.CRDTLayer != nil, blocking the v2 ingest call below
		// (IngestValidatorVote) on the legacy engine's readiness even though
		// it only writes to VoteCRDTLayer. The legacy write that guard used
		// to also protect has since been removed outright (W4, legacy-CRDT
		// migration Phase 3) — there is no remaining CRDTLayer reference in
		// this file to guard.
		if listenerNode == nil {
			logger().Error(logger_ctx, "Listener node not initialized", nil,
				ion.String("function", "SubscriptionService.handleReceivedMessage"))
			return errors.New("listener node not initialized")
		}

		// Add vote to CRDT directly
		voteData := make(map[string]interface{})
		if err := json.Unmarshal([]byte(msg.Data.Message), &voteData); err != nil {
			logger().Error(logger_ctx, "Failed to unmarshal vote message", err,
				ion.String("function", "SubscriptionService.handleReceivedMessage"))
			return errors.New("failed to unmarshal vote message: " + err.Error())
		}

		if _, exists := voteData["vote"]; exists {
			// Extract block hash from vote for proper scoping
			blockHashRaw, hasBlockHash := voteData["block_hash"]
			blockHash, _ := blockHashRaw.(string)
			if !hasBlockHash || blockHash == "" {
				logger().Error(logger_ctx, "Vote missing block_hash; skipping vote processing trigger", nil,
					ion.String("function", "SubscriptionService.handleReceivedMessage"))
				blockHash = "" // Will cause processVotesAndTriggerBFT to skip processing
			}

			// Stage 4 (JMDN-CRDT-VOTE-MIGRATION-LLD.md): extract height so it
			// can be threaded to ProcessVotesFromCRDT, which now requires it
			// (avcvotes.TallyBlock keys by height+blockHash, not blockHash
			// alone). encoding/json decodes a JSON number into interface{} as
			// float64, never uint64 directly — must convert explicitly. Zero
			// on messages from nodes that predate the Height field
			// (PubSubMessages.Vote.Height); the v2 read path treats
			// height==0 as "unknown" rather than a real genesis vote (see
			// that field's doc comment), same posture the legacy path (which
			// ignores height entirely) already has by omission.
			var blockHeight uint64
			if heightRaw, hasHeight := voteData["height"]; hasHeight {
				if heightF, ok := heightRaw.(float64); ok && heightF >= 0 {
					blockHeight = uint64(heightF)
				}
			}

			// D-26(a): key on msg.Sender — the libp2p-AUTHENTICATED publisher —
			// not on msg.Data.Sender, which the publisher chooses. Keying on
			// the payload field let any peer write elements under any other
			// peer's CRDT key; keying on the authenticated identity makes that
			// structurally impossible rather than merely checked, because a
			// peer cannot publish under an identity it does not hold a key for.
			//
			// msg.Data.Sender is now only a claim. It is no longer read for
			// anything, but a disagreement is worth surfacing: post-phase-2
			// there is no honest reason for the two to differ, so a mismatch
			// is either a stale pre-phase-1 publisher or an attempted
			// impersonation. Logged, not rejected — the write is already safe
			// because it is keyed on the authenticated id regardless.
			if msg.Data.Sender != "" && msg.Data.Sender != msg.Sender {
				logger().Warn(logger_ctx, "vote payload sender disagrees with the authenticated publisher — keying on the authenticated one (D-26a)",
					ion.String("authenticated_sender", msg.Sender.String()),
					ion.String("claimed_sender", msg.Data.Sender.String()),
					ion.String("function", "SubscriptionService.handleReceivedMessage"))
			}

			// "Count every validator's vote in the buddy tally again" LLD, C5:
			// ingest into the v2, block-keyed vote CRDT — the only keyspace
			// the tally reads. This used to be ordered deliberately ahead of
			// a legacy write below it, so that write's own failure path
			// could never cost a vote the tally would otherwise have
			// counted — that legacy write was removed outright (W4,
			// legacy-CRDT migration Phase 3), so there is nothing left to be
			// ordered ahead of; this call is now simply the ingest. Keyed on
			// msg.Sender, the authenticated identity (D-26a), never
			// msg.Data.Sender. Non-fatal: an unsigned/malformed vote is
			// simply not counted, logged, not an error.
			if err := Structs.IngestValidatorVote(listenerNode.VoteCRDTLayer, msg.Sender, msg.Data.Message, "pubsub"); err != nil {
				logger().Warn(logger_ctx, "validator vote: v2 CRDT ingest failed (vote not counted by this buddy)",
					ion.Err(err),
					ion.String("sender", msg.Sender.String()),
					ion.String("function", "SubscriptionService.handleReceivedMessage"))
			}

			// W4 (legacy-CRDT migration, Phase 3 — stop legacy writes): this
			// used to also write the authenticated sender's vote into the
			// legacy CRDT. Not deleted outright — see W1's comment in
			// Vote/Trigger.go for why. The v2 ingest above is independent
			// and unaffected.

			// Only trigger vote processing once (check if already triggered)
			voteProcessingMutex.Lock()
			if !voteProcessingTriggered {
				voteProcessingTriggered = true
				voteProcessingMutex.Unlock()
				// Trigger vote processing after a delay to collect more votes
				// Increased from 10s to 30s to handle network delays and ensure votes are collected
				LocalGRO.Go(GRO.BuddyNodesMessageProtocolThread, func(ctx context.Context) error {
					// Wait 30 seconds to collect more votes, but stop at
					// shutdown: GRO cancels ctx and waits for this goroutine,
					// and votes must not be processed while the node shuts down.
					select {
					case <-ctx.Done():
						voteProcessingMutex.Lock()
						voteProcessingTriggered = false
						voteProcessingMutex.Unlock()
						return nil
					case <-time.After(30 * time.Second):
					}
					processVotesAndTriggerBFT(logger_ctx, listenerNode, blockHash, blockHeight)
					voteProcessingMutex.Lock()
					voteProcessingTriggered = false // Reset flag after processing
					voteProcessingMutex.Unlock()
					return nil
				})
			} else {
				voteProcessingMutex.Unlock()
			}
		}

		return nil

	case config.Type_Publish:
		// Check if it's a BFT vote (has Phase and RoundID)
		if msg.Data.Phase != "" && msg.Data.RoundID != "" {
			logger().Debug(logger_ctx, "Processing BFT vote via PUBLISH",
				ion.String("topic", config.PubSub_ConsensusChannel),
				ion.String("round_id", msg.Data.RoundID),
				ion.String("phase", msg.Data.Phase),
				ion.String("function", "SubscriptionService.handleReceivedMessage"))

			return s.handleVoteSubmission(logger_ctx, msg)
		}

		// Regular publish message
		logger().Debug(logger_ctx, "Processing publish message from pubsub",
			ion.String("topic", config.PubSub_ConsensusChannel),
			ion.String("function", "SubscriptionService.handleReceivedMessage"))

		return nil

	case config.Type_AskForSubscription:
		logger().Debug(logger_ctx, "Processing subscription request from pubsub",
			ion.String("topic", config.PubSub_ConsensusChannel),
			ion.String("function", "SubscriptionService.handleReceivedMessage"))

		return s.handleSubscriptionRequest(logger_ctx, msg)

	case config.Type_ToBeProcessed:
		logger().Debug(logger_ctx, "Processing TO_BE_PROCESSED message",
			ion.String("topic", config.PubSub_ConsensusChannel),
			ion.String("message_id", hex.EncodeToString([]byte(msg.ID))),
			ion.String("function", "SubscriptionService.handleReceivedMessage"))

		return nil

	case config.Type_VerifySubscription:
		// Only the sequencer's request gets here: replies and this node's own
		// echoes were ignored before the sequencer check
		// (isVerifySubscriptionReplyOrEcho), and requests from other peers
		// were dropped by it where a pin is enforced.
		logger().Info(logger_ctx, "Processing verify subscription request from pubsub", //hotpath:ok once per round (one VERIFY_SUBSCRIPTION per round)
			ion.String("topic", config.PubSub_ConsensusChannel),
			ion.String("sender", msg.Sender.String()),
			ion.String("function", "SubscriptionService.handleReceivedMessage"))

		return s.handleVerifySubscriptionRequest(logger_ctx, msg)

	case config.Type_L1Commit:
		// Prevent self-echo: the originating node already wrote it before broadcasting.
		if msg.Sender == s.pubSub.Host.ID() {
			return nil
		}
		return s.handleL1Commit(logger_ctx, msg)

	case config.Type_L1CommitRange:
		if msg.Sender == s.pubSub.Host.ID() {
			return nil
		}
		return s.handleL1CommitRange(logger_ctx, msg)

	default:
		// Debugging in the default case
		logger().Debug(logger_ctx, "Received message with unknown stage",
			ion.String("stage", string(msg.Data.ACK.Stage)),
			ion.String("topic", config.PubSub_ConsensusChannel),
			ion.String("function", "SubscriptionService.handleReceivedMessage"))
		return nil
	}
}

// ========== BFT HANDLER METHODS ==========

//jmdn:hotpath
func (s *SubscriptionService) handleVoteSubmission(logger_ctx context.Context, msg *AVCStruct.GossipMessage) error {
	if s.bftAdapter == nil {
		logger().Debug(logger_ctx, "BFT adapter not set, ignoring vote",
			ion.String("topic", config.PubSub_ConsensusChannel),
			ion.String("function", "SubscriptionService.handleVoteSubmission"))
		return nil
	}

	// Route to appropriate handler based on phase
	switch msg.Data.Phase {
	case "PREPARE":
		return s.handlePrepareVote(logger_ctx, msg)
	case "COMMIT":
		return s.handleCommitVote(logger_ctx, msg)
	}

	logger().Debug(logger_ctx, "Unknown vote phase",
		ion.String("phase", msg.Data.Phase),
		ion.String("topic", config.PubSub_ConsensusChannel),
		ion.String("function", "SubscriptionService.handleVoteSubmission"))
	return nil
}

func (s *SubscriptionService) handlePrepareVote(logger_ctx context.Context, msg *AVCStruct.GossipMessage) error {
	logger().Info(logger_ctx, "Processing PREPARE vote",
		ion.String("topic", config.PubSub_ConsensusChannel),
		ion.String("round_id", msg.Data.RoundID),
		ion.String("sender", msg.Sender.String()),
		ion.String("function", "SubscriptionService.handlePrepareVote"))

	if s.bftAdapter != nil {
		return s.bftAdapter.HandlePrepareVote(msg)
	}

	return nil
}

func (s *SubscriptionService) handleCommitVote(logger_ctx context.Context, msg *AVCStruct.GossipMessage) error {
	logger().Info(logger_ctx, "Processing COMMIT vote",
		ion.String("topic", config.PubSub_ConsensusChannel),
		ion.String("round_id", msg.Data.RoundID),
		ion.String("sender", msg.Sender.String()),
		ion.String("function", "SubscriptionService.handleCommitVote"))

	if s.bftAdapter != nil {
		return s.bftAdapter.HandleCommitVote(msg)
	}

	return nil
}

// ========== EXISTING METHODS ==========
// handleSubscriptionRequest processes subscription requests from other nodes
//
//jmdn:hotpath
func (s *SubscriptionService) handleSubscriptionRequest(logger_ctx context.Context, msg *AVCStruct.GossipMessage) error {
	logger().Debug(logger_ctx, "Handling subscription request from pubsub",
		ion.String("topic", config.PubSub_ConsensusChannel),
		ion.String("sender", msg.Sender.String()),
		ion.String("function", "SubscriptionService.handleSubscriptionRequest"))

	// In a real implementation, you would:
	// 1. Validate the requesting node
	// 2. Check if the node is authorized to subscribe
	// 3. Add the node to your buddy list
	// 4. Send a response back to the requesting node

	// For now, we'll just log the request
	logger().Debug(logger_ctx, "Subscription request received from",
		ion.String("sender", msg.Sender.String()),
		ion.String("topic", config.PubSub_ConsensusChannel),
		ion.String("function", "SubscriptionService.handleSubscriptionRequest"))

	return nil
}

// HandleStreamSubscriptionRequest handles subscription requests received via stream
// This method can be called from ListenerHandler to delegate subscription processing
func (s *SubscriptionService) HandleStreamSubscriptionRequest(logger_ctx context.Context, channelName string) error {
	if s.pubSub == nil {
		err := errors.New("SubscriptionService.HandleStreamSubscriptionRequest - pubsub not available")
		logger().Error(logger_ctx, err.Error(),
			err,
			ion.String("channel", channelName),
			ion.String("function", "SubscriptionService.HandleStreamSubscriptionRequest"))
		return err
	}

	// start trace
	tracer := logger().Tracer("SubscriptionService")
	logger_ctx, span := tracer.Start(logger_ctx, "SubscriptionService.HandleStreamSubscriptionRequest")
	defer span.End()

	logger().Info(logger_ctx, "Handling stream subscription request",
		ion.String("channel", channelName),
		ion.String("function", "SubscriptionService.HandleStreamSubscriptionRequest"))

	// Define the consensus channel in this node's pubsub instance if it doesn't exist
	s.pubSub.Mutex.Lock()
	if _, exists := s.pubSub.ChannelAccess[channelName]; !exists {
		// Channel doesn't exist, create it as public so this node can subscribe
		allowedMap := make(map[peer.ID]bool)
		allowedMap[s.pubSub.Host.ID()] = true

		s.pubSub.ChannelAccess[channelName] = &AVCStruct.ChannelAccess{
			ChannelName:  channelName,
			AllowedPeers: allowedMap,
			IsPublic:     true, // Make it public so node can subscribe
			Creator:      s.pubSub.Host.ID(),
		}

		logger().Info(logger_ctx, "Created channel locally for peer",
			ion.String("channel", channelName),
			ion.String("peer", s.pubSub.Host.ID().String()),
			ion.String("function", "SubscriptionService.HandleStreamSubscriptionRequest"))
	}
	s.pubSub.Mutex.Unlock()

	// Subscribe through GossipSub, registering the message-routing handler at
	// most once per (pubsub instance, channel). The sequencer asks every
	// committee member to subscribe at the start of every round
	// (Sequencer/Communication.go askPeersForSubscription ->
	// ListenerHandler.handleAskForSubscription), and a validator does not
	// unsubscribe between rounds, so Connector.Subscribe here added one more
	// handler per round and every consensus message was then handled once per
	// round since boot (2026-12-10 mainnet: 459 handlers after ~47 h). A
	// repeat request now finds the handler registered and succeeds without
	// adding another; once the handler is gone (Unsubscribe, subscription
	// ended), the next request registers it again.
	logger().Info(logger_ctx, "About to call Connector.SubscribeOnce for",
		ion.String("channel", channelName),
		ion.String("function", "SubscriptionService.HandleStreamSubscriptionRequest"))
	// The handler outlives this request (SubscribeOnce keeps the first
	// request's closure while the node runs), so it must not handle messages
	// under this request's context; see messageRoutingContext.
	routeCtx := messageRoutingContext(logger_ctx)
	added, err := Connector.SubscribeOnce(logger_ctx, s.pubSub, channelName, routingHandlerKey(s.pubSub), func(msg *AVCStruct.GossipMessage) {
		if h := routeMessageHook.Load(); h != nil {
			(*h)(routeCtx, msg)
		}
		logger().Debug(routeCtx, "Received message on channel",
			ion.String("channel", channelName),
			ion.String("message_id", hex.EncodeToString([]byte(msg.ID))),
			ion.String("sender", msg.Sender.String()),
			ion.String("topic", msg.Topic),
			ion.String("function", "SubscriptionService.HandleStreamSubscriptionRequest"))

		// Handle the received message by processing it through the message router
		if err := s.handleReceivedMessage(routeCtx, msg); err != nil {
			logger().Error(routeCtx, "Failed to handle received message", err,
				ion.String("channel", channelName),
				ion.String("message_id", hex.EncodeToString([]byte(msg.ID))),
				ion.String("sender", msg.Sender.String()),
				ion.String("topic", msg.Topic),
				ion.String("function", "SubscriptionService.HandleStreamSubscriptionRequest"))
		}
	})

	if err != nil {
		logger().Error(logger_ctx, "Failed to subscribe to channel", err,
			ion.String("channel", channelName),
			ion.String("function", "SubscriptionService.HandleStreamSubscriptionRequest"))
		return errors.New("failed to subscribe to " + channelName + ": " + err.Error())
	}

	logger().Info(logger_ctx, "Successfully subscribed to channel",
		ion.String("channel", channelName),
		ion.Bool("handler_added", added),
		ion.String("function", "SubscriptionService.HandleStreamSubscriptionRequest"))

	return nil
}

// messageRoutingContext returns the context the routing handler registered by
// HandleStreamSubscriptionRequest handles every message under. It keeps ctx's
// values but drops its span and its cancellation: the request's span has ended
// by the time messages arrive, so inheriting it would stamp every per-message
// log with the first request's trace_id and hang every child span (BFT, votes,
// verify replies) under it for the life of the node; and the request's
// cancellation must not reach message handling. Spans started while handling
// a message become new roots.
func messageRoutingContext(ctx context.Context) context.Context {
	return trace.ContextWithSpanContext(context.WithoutCancel(ctx), trace.SpanContext{})
}

// routeHook observes each message the routing handler takes, with the context
// it handles the message under. Tests only; nil in production.
type routeHook func(context.Context, *AVCStruct.GossipMessage)

var routeMessageHook atomic.Pointer[routeHook]

// sequencerControlDropHook observes each message handleReceivedMessage drops
// because it is a sequencer-only control message not published by the
// sequencer (the path that logs a Warn). Tests only; nil in production.
var sequencerControlDropHook atomic.Pointer[func(*AVCStruct.GossipMessage)]

// verifySubscriptionReply is the Message text of a validator's reply to the
// sequencer's VERIFY_SUBSCRIPTION request. The reply carries the same ACK
// stage as the request, so this text is what tells the two apart.
const verifySubscriptionReply = "Subscription verified"

// routingHandlerKey is the SubscriptionManager handler key of the
// message-routing handler HandleStreamSubscriptionRequest registers for gps.
// The manager keeps handlers per topic, so with the topic this identifies one
// (pubsub instance, channel) pair. A registered handler holds its
// SubscriptionService and so gps, which therefore cannot be freed and its
// address reused while the key is in use.
func routingHandlerKey(gps *AVCStruct.GossipPubSub) string {
	return fmt.Sprintf("SubscriptionService.route/%p", gps)
}

func (s *SubscriptionService) GetMyBuddyID() string {
	if s.myBuddyID != "" {
		return s.myBuddyID
	}
	return s.pubSub.Host.ID().String()
}

//jmdn:hotpath
func (s *SubscriptionService) handleBFTRequest(logger_ctx context.Context, msg *AVCStruct.GossipMessage) error {
	// If no factory is set, just log and return
	if s.adapterFactory == nil {
		logger().Info(logger_ctx, "BFT adapter factory not configured, ignoring BFT request", //hotpath:ok once per round (one BFT request per round)
			ion.String("topic", config.PubSub_ConsensusChannel),
			ion.String("function", "SubscriptionService.handleBFTRequest"))
		return nil
	}

	var reqData struct {
		Round          uint64
		BlockHash      string
		GossipsubTopic string
		AllBuddies     []struct {
			ID        string
			Decision  string
			PublicKey []byte
		}
	}

	if err := json.Unmarshal([]byte(msg.Data.Message), &reqData); err != nil {
		return errors.New("failed to parse BFT request: " + err.Error())
	}

	myBuddyID := s.GetMyBuddyID()
	amIaBuddy := false

	buddies := make([]BuddyInput, 0)
	for _, buddy := range reqData.AllBuddies {
		decision := Accept
		if buddy.Decision == "REJECT" {
			decision = Reject
		}

		buddies = append(buddies, BuddyInput{
			ID:        buddy.ID,
			Decision:  decision,
			PublicKey: buddy.PublicKey,
		})

		if buddy.ID == myBuddyID {
			amIaBuddy = true
		}
	}

	if !amIaBuddy {
		logger().Info(logger_ctx, "Not in buddy list, skipping consensus", //hotpath:ok once per round
			ion.Int64("round", int64(reqData.Round)),
			ion.String("function", "SubscriptionService.handleBFTRequest"))
		return nil
	}

	logger().Info(logger_ctx, "I'm a buddy! Starting consensus", //hotpath:ok once per round
		ion.Int64("round", int64(reqData.Round)),
		ion.String("function", "SubscriptionService.handleBFTRequest"))

	LocalGRO.Go(GRO.BuddyNodesMessageProtocolThread, func(ctx context.Context) error {
		if s.bftAdapter == nil {
			adapter, err := s.adapterFactory(
				context.Background(),
				s.pubSub,
				reqData.GossipsubTopic,
			)
			if err != nil {
				logger().Error(logger_ctx, "Failed to create BFT adapter", err,
					ion.String("function", "SubscriptionService.handleBFTRequest"))
				return errors.New("failed to create BFT adapter: " + err.Error())
			}
			s.bftAdapter = adapter
		}

		result, err := s.bftAdapter.ProposeConsensus(
			context.Background(),
			reqData.Round,
			reqData.BlockHash,
			myBuddyID,
			buddies,
		)

		if err != nil {
			logger().Error(logger_ctx, "Consensus failed", err,
				ion.Int64("round", int64(reqData.Round)),
				ion.String("function", "SubscriptionService.handleBFTRequest"))
		} else {
			logger().Info(logger_ctx, "Consensus completed successfully", //hotpath:ok once per round
				ion.Int64("round", int64(reqData.Round)),
				ion.String("decision", string(result.Decision)),
				ion.Bool("accepted", result.BlockAccepted),
				ion.String("function", "SubscriptionService.handleBFTRequest"))
		}
		return err
	})

	return nil
}

// processVotesAndTriggerBFT processes votes from CRDT and triggers BFT consensus
// If blockHash is empty, processing is skipped to avoid mixing votes from different blocks
func processVotesAndTriggerBFT(logger_ctx context.Context, listenerNode *AVCStruct.BuddyNode, blockHash string, blockHeight uint64) {
	// G2 (legacy-CRDT gate cleanup): this used to also require
	// listenerNode.CRDTLayer != nil, blocking this function's only real work
	// (Structs.ProcessVotesFromCRDT below, v2-only) on the legacy engine's
	// readiness. No legacy write happens in this function, so no replacement
	// check is needed.
	if listenerNode == nil {
		err := errors.New("cannot process votes - listener node not initialized")
		logger().Error(logger_ctx, err.Error(),
			err,
			ion.String("function", "SubscriptionService.processVotesAndTriggerBFT"))
		return
	}

	if blockHash == "" {
		logger().Error(logger_ctx, "Cannot Scope Votes",
			errors.New("skipping vote processing - block hash not available (cannot scope votes)"),
			ion.String("function", "SubscriptionService.processVotesAndTriggerBFT"))
		return
	}

	logger().Info(logger_ctx, "Processing votes and triggering BFT",
		ion.String("block_hash", blockHash),
		ion.String("function", "SubscriptionService.processVotesAndTriggerBFT"))

	// Process votes from CRDT with block hash filtering
	result, _, _, _, err := Structs.ProcessVotesFromCRDT(logger_ctx, listenerNode, blockHash, blockHeight)
	if err != nil {
		if errors.Is(err, Structs.ErrNoVotesInCRDT) {
			// Votes not replicated here yet — nothing to push this time; the
			// sequencer's pull path (handleVoteResultRequest) retries.
			logger().Warn(logger_ctx, "No votes in CRDT yet; skipping BFT trigger",
				ion.String("block_hash", blockHash),
				ion.Uint64("height", blockHeight),
				ion.String("function", "SubscriptionService.processVotesAndTriggerBFT"))
			return
		}
		logger().Error(logger_ctx, "Failed to process votes from CRDT", err,
			ion.String("function", "SubscriptionService.processVotesAndTriggerBFT"))
		return
	}

	// Get the vote result and use it for BFT consensus
	// The result is: 1 for accept, -1 for reject
	bftDecision := "REJECT"
	if result > 0 {
		bftDecision = "ACCEPT"

	}

	logger().Info(logger_ctx, "Vote Result from VoteAggregation",
		ion.Int64("result", int64(result)),
		ion.String("bft_decision", bftDecision),
		ion.String("function", "SubscriptionService.processVotesAndTriggerBFT"))

	// Push the vote result to the sequencer directly.
	// The sequencer also polls via CollectVoteResultsFromBuddies (pull path),
	// but the pull path depends on handleVoteResultRequest having a valid
	// listenerNode at query time. The push path is the reliable primary signal.
	sendVoteResultToSequencer(logger_ctx, listenerNode, result)

	logger().Info(logger_ctx, "Vote processing completed, result pushed to sequencer",
		ion.String("function", "SubscriptionService.processVotesAndTriggerBFT"))
}

// sendVoteResultToSequencer sends the vote result back to the sequencer via SubmitMessageProtocol
func sendVoteResultToSequencer(logger_ctx context.Context, listenerNode *AVCStruct.BuddyNode, result int8) {
	logger().Info(logger_ctx, "Sending vote result to sequencer",
		ion.String("listener_node", listenerNode.PeerID.String()),
		ion.Int64("result", int64(result)),
		ion.String("function", "SubscriptionService.sendVoteResultToSequencer"))

	if listenerNode == nil || listenerNode.PeerID == "" {
		logger().Error(logger_ctx, "Cannot send vote result - listener node not initialized",
			errors.New("Cannot send vote result - listener node not initialized"),
			ion.String("function", "SubscriptionService.sendVoteResultToSequencer"))
		return
	}

	// Get the host from the current buddy node
	if listenerNode.Host == nil {
		logger().Error(logger_ctx, "Cannot send vote result - buddy node host not initialized",
			errors.New("Cannot send vote result - buddy node host not initialized"),
			ion.String("function", "SubscriptionService.sendVoteResultToSequencer"))
		return
	}

	// Get the sequencer peer ID from the subscription cache
	// The sequencer is the first peer in the cache (from when we subscribed)
	currentPeerID := listenerNode.PeerID
	currentHostID := listenerNode.Host.ID()

	var sequencerPeerID peer.ID
	found := false

	// Path 1: pubsub buddy node list (set on buddy nodes when the sequencer
	// broadcasts its buddy list at consensus start).
	pubSubNode := AVCStruct.NewGlobalVariables().Get_PubSubNode()
	if pubSubNode != nil {
		for _, pid := range pubSubNode.BuddyNodes.Buddies_Nodes {
			if pid == currentPeerID || pid == currentHostID {
				continue
			}
			sequencerPeerID = pid
			found = true
			break
		}
	}

	// Path 2: consensus message cache — SequencerID is explicitly set by the
	// sequencer at round start for exactly this purpose ("so voters know where
	// to send votes"). Used when pubSubNode has no buddy list (common on buddy nodes).
	if !found {
		for _, msg := range AVCStruct.SnapshotConsensusMessages() {
			if msg == nil || msg.SequencerID == "" {
				continue
			}
			pid, err := peer.Decode(msg.SequencerID)
			if err != nil {
				continue
			}
			if pid == currentPeerID || pid == currentHostID {
				continue // this node IS the sequencer — no-op
			}
			sequencerPeerID = pid
			found = true
			logger().Info(logger_ctx, "sendVoteResultToSequencer: resolved sequencer from consensus cache",
				ion.String("sequencer_id", msg.SequencerID),
				ion.String("function", "SubscriptionService.sendVoteResultToSequencer"))
			break
		}
	}

	if !found {
		// Node is the sequencer itself (no non-self peer found anywhere) — no-op.
		logger().Warn(logger_ctx, "sendVoteResultToSequencer: sequencer peer not found — node is likely the sequencer itself",
			ion.String("function", "SubscriptionService.sendVoteResultToSequencer"))
		return
	}

	host := listenerNode.Host

	logger().Info(logger_ctx, "Sending vote result",
		ion.Int64("result", int64(result)),
		ion.String("sequencer_peer_id", sequencerPeerID.String()),
		ion.String("function", "SubscriptionService.sendVoteResultToSequencer"))

	// Create vote result message
	resultMessageBytes, err := json.Marshal(map[string]interface{}{
		"result":    result,
		"timestamp": time.Now().UTC().Unix(),
		"node":      listenerNode.PeerID.String(),
	})

	if err != nil {
		logger().Error(logger_ctx, "Failed to marshal result message", err,
			ion.String("function", "SubscriptionService.sendVoteResultToSequencer"))
		return
	}

	resultMessage := string(resultMessageBytes)

	ackMessage := AVCStruct.NewACKBuilder().True_ACK_Message(listenerNode.PeerID, config.Type_VoteResult)
	message := AVCStruct.NewMessageBuilder(nil).
		SetSender(listenerNode.PeerID).
		SetMessage(resultMessage).
		SetTimestamp(time.Now().UTC().Unix()).
		SetACK(ackMessage)

	// Open a stream to the sequencer
	stream, err := host.NewStream(context.Background(), sequencerPeerID, config.SubmitMessageProtocol)
	if err != nil {
		logger().Error(logger_ctx, "Failed to open stream to sequencer", err,
			ion.String("function", "SubscriptionService.sendVoteResultToSequencer"))
		return
	}
	defer stream.Close()

	// Serialize and send the message
	messageBytes, err := json.Marshal(message)
	if err != nil {
		logger().Error(logger_ctx, "Failed to marshal message", err,
			ion.String("function", "SubscriptionService.sendVoteResultToSequencer"))
		return
	}

	writer := bufio.NewWriter(stream)
	_, err = writer.WriteString(string(messageBytes) + string(rune(config.Delimiter)))
	if err != nil {
		logger().Error(logger_ctx, "Failed to write message", err,
			ion.String("function", "SubscriptionService.sendVoteResultToSequencer"))
		return
	}

	err = writer.Flush()
	if err != nil {
		logger().Error(logger_ctx, "Failed to flush message", err,
			ion.String("function", "SubscriptionService.sendVoteResultToSequencer"))
		return
	}

	logger().Info(logger_ctx, "Vote result sent to sequencer successfully",
		ion.Int64("result", int64(result)),
		ion.String("message", resultMessage),
		ion.String("function", "SubscriptionService.sendVoteResultToSequencer"))
}

// handleVerifySubscriptionRequest processes verification requests from the sequencer
//
//jmdn:hotpath
func (s *SubscriptionService) handleVerifySubscriptionRequest(logger_ctx context.Context, msg *AVCStruct.GossipMessage) error {
	logger().Info(logger_ctx, "Handling verify subscription request from sequencer", //hotpath:ok once per round (one VERIFY_SUBSCRIPTION per round)
		ion.String("sender", msg.Sender.String()),
		ion.String("topic", config.PubSub_ConsensusChannel),
		ion.String("function", "SubscriptionService.handleVerifySubscriptionRequest"))

	// Verify that we are indeed subscribed (sanity check)
	// We are processing this message, so we must be subscribed, but good to check state
	// In a real implementation, you might check internal state or config

	// Create a response message
	// The stage must be Type_VerifySubscription as expected by the Sequencer's verification handler
	ack := AVCStruct.NewACKBuilder().
		True_ACK_Message(s.pubSub.Host.ID(), config.Type_VerifySubscription)

	responseMsg := AVCStruct.NewMessageBuilder(nil).
		SetSender(s.pubSub.Host.ID()).
		SetMessage(verifySubscriptionReply).
		SetTimestamp(time.Now().UTC().Unix()).
		SetACK(ack)

	// Publish the response back to the channel
	logger().Info(logger_ctx, "Sending verification response", //hotpath:ok once per round (one reply per VERIFY_SUBSCRIPTION)
		ion.String("sender", s.pubSub.Host.ID().String()),
		ion.String("topic", config.PubSub_ConsensusChannel),
		ion.String("function", "SubscriptionService.handleVerifySubscriptionRequest"))

	if err := Publisher.Publish(logger_ctx, s.pubSub, config.PubSub_ConsensusChannel, responseMsg, nil); err != nil {
		logger().Error(logger_ctx, "Failed to publish verification response", err,
			ion.String("function", "SubscriptionService.handleVerifySubscriptionRequest"))
		return err
	}

	return nil
}

// handleL1Commit processes a Type_L1Commit message broadcast by the sequencer node.
// It updates the local block record with L1 finality data (tx hash + L1 block number).
// Apply logic is shared with the HTTP ingestion path and the PubSubConnector
// package's identical handler via the l1finality package — see its doc comment.
//
//jmdn:hotpath
func (s *SubscriptionService) handleL1Commit(logger_ctx context.Context, msg *AVCStruct.GossipMessage) error {
	var payload l1finality.CommitPayload
	if err := json.Unmarshal([]byte(msg.Data.Message), &payload); err != nil {
		logger().Error(logger_ctx, "Failed to parse L1 commit payload", err,
			ion.String("function", "SubscriptionService.handleL1Commit"))
		return err
	}

	if err := payload.Validate(); err != nil {
		logger().Debug(logger_ctx, "Skipping L1 commit: "+err.Error(),
			ion.String("function", "SubscriptionService.handleL1Commit"))
		return nil
	}

	// SECURITY (Ibnu76): only the pinned sequencer may stamp L1 finality. msg.Sender
	// is the gossipsub StrictSign-authenticated originator, so a non-sequencer peer's
	// forged commit is dropped here instead of poisoning the block record.
	if proceed, enforced := l1finality.AuthorizeGossipSender(msg.Sender.String()); !proceed {
		logger().Warn(logger_ctx, "Dropping L1 commit: authenticated sender is not the pinned sequencer (unauthorized forgery)",
			ion.String("sender", msg.Sender.String()),
			ion.Int64("block_number", int64(payload.BlockNumber)),
			ion.String("function", "SubscriptionService.handleL1Commit"))
		return nil
	} else if !enforced {
		logger().Warn(logger_ctx, "Applying L1 commit WITHOUT sender authentication — consensus.sequencer_pinned_peer_id is unset (set it to enforce; required in production posture)",
			ion.String("sender", msg.Sender.String()),
			ion.Int64("block_number", int64(payload.BlockNumber)),
			ion.String("function", "SubscriptionService.handleL1Commit"))
	}

	ctx, cancel := context.WithTimeout(logger_ctx, 15*time.Second)
	defer cancel()

	conn, err := DB_OPs.GetMainDBConnectionandPutBack(ctx)
	if err != nil {
		logger().Error(logger_ctx, "DB connection failed for L1 commit update", err,
			ion.String("function", "SubscriptionService.handleL1Commit"))
		return err
	}

	found, err := l1finality.ApplyCommit(conn, payload)
	if err != nil {
		logger().Error(logger_ctx, "Failed to update block with L1 finality", err,
			ion.Int64("block_number", int64(payload.BlockNumber)),
			ion.String("function", "SubscriptionService.handleL1Commit"))
		return err
	}
	if !found {
		// Block may not exist on this peer yet; treat as non-fatal.
		logger().Debug(logger_ctx, "Block not found for L1 commit update (non-fatal)",
			ion.Int64("block_number", int64(payload.BlockNumber)),
			ion.String("function", "SubscriptionService.handleL1Commit"))
		return nil
	}

	logger().Info(logger_ctx, "L1 finality applied from peer broadcast", //hotpath:ok once per L1 commit
		ion.Int64("block_number", int64(payload.BlockNumber)),
		ion.String("l1_tx_hash", payload.L1TxHash),
		ion.Int64("l1_block_number", int64(payload.L1BlockNumber)),
		ion.String("function", "SubscriptionService.handleL1Commit"))

	return nil
}

// handleL1CommitRange processes a Type_L1CommitRange gossip message, updating every
// block in [start_block, end_block] with the shared L1 tx hash and L1 block number.
// Apply logic is shared via the l1finality package (see handleL1Commit above).
//
//jmdn:hotpath
func (s *SubscriptionService) handleL1CommitRange(logger_ctx context.Context, msg *AVCStruct.GossipMessage) error {
	var payload l1finality.RangePayload
	if err := json.Unmarshal([]byte(msg.Data.Message), &payload); err != nil {
		logger().Error(logger_ctx, "Failed to parse L1 commit range payload", err,
			ion.String("function", "SubscriptionService.handleL1CommitRange"))
		return err
	}

	if err := payload.Validate(); err != nil {
		logger().Debug(logger_ctx, "Skipping L1 commit range: "+err.Error(),
			ion.String("function", "SubscriptionService.handleL1CommitRange"))
		return nil
	}

	// SECURITY (Ibnu76): only the pinned sequencer may stamp L1 finality — one forged
	// range message could otherwise poison up to MaxRangeSpan blocks.
	if proceed, enforced := l1finality.AuthorizeGossipSender(msg.Sender.String()); !proceed {
		logger().Warn(logger_ctx, "Dropping L1 commit range: authenticated sender is not the pinned sequencer (unauthorized forgery)",
			ion.String("sender", msg.Sender.String()),
			ion.Int64("start_block", int64(payload.StartBlock)),
			ion.Int64("end_block", int64(payload.EndBlock)),
			ion.String("function", "SubscriptionService.handleL1CommitRange"))
		return nil
	} else if !enforced {
		logger().Warn(logger_ctx, "Applying L1 commit range WITHOUT sender authentication — consensus.sequencer_pinned_peer_id is unset (set it to enforce; required in production posture)",
			ion.String("sender", msg.Sender.String()),
			ion.String("function", "SubscriptionService.handleL1CommitRange"))
	}

	ctx, cancel := context.WithTimeout(logger_ctx, 60*time.Second)
	defer cancel()

	conn, err := DB_OPs.GetMainDBConnectionandPutBack(ctx)
	if err != nil {
		logger().Error(logger_ctx, "DB connection failed for L1 commit range update", err,
			ion.String("function", "SubscriptionService.handleL1CommitRange"))
		return err
	}

	updated, skipped, applyErr := l1finality.ApplyRange(conn, payload)
	if applyErr != nil {
		// S3: a regressing (replay/rollback) range from a peer broadcast is dropped fail-closed.
		logger().Error(logger_ctx, "L1 range finality rejected from peer broadcast", applyErr,
			ion.Int64("start_block", int64(payload.StartBlock)),
			ion.Int64("end_block", int64(payload.EndBlock)),
			ion.String("function", "SubscriptionService.handleL1CommitRange"))
		return applyErr
	}

	logger().Info(logger_ctx, "L1 range finality applied from peer broadcast", //hotpath:ok once per L1 commit range
		ion.Int64("start_block", int64(payload.StartBlock)),
		ion.Int64("end_block", int64(payload.EndBlock)),
		ion.String("l1_tx_hash", payload.L1TxHash),
		ion.Int64("updated", int64(updated)),
		ion.Int64("skipped", int64(skipped)),
		ion.String("function", "SubscriptionService.handleL1CommitRange"))

	return nil
}

// sequencerControlAllowed reports whether msg may be acted on. Sequencer-only
// control messages pass only when gossipsub signed them (SenderAuthenticated)
// and the publisher is the sequencer; every other stage passes unchanged.
//
// VERIFY_SUBSCRIPTION is one of them: only the sequencer sends the request
// (Sequencer.VerifySubscriptions -> VerificationService), and each one makes a
// validator log and publish a reply, so from any other peer it would be a
// per-message log and publish lever on every subscribed validator. Validators'
// replies carry the same stage; handleReceivedMessage ignores them (and its own
// echoes) silently before calling this, so only requests are checked here.
func sequencerControlAllowed(msg *AVCStruct.GossipMessage) bool {
	switch msg.Data.ACK.Stage {
	case config.Type_BFTRequest, config.Type_EndPubSub, config.Type_AskForSubscription, config.Type_VerifySubscription:
		ok, _ := sequencerid.AuthorizeSender(msg.Sender.String(), msg.SenderAuthenticated)
		return ok
	}
	return true
}

// isVerifySubscriptionReplyOrEcho reports whether msg is a VERIFY_SUBSCRIPTION
// message this node must ignore without acting or logging: a validator's
// "Subscription verified" reply (it shares the request's stage), or this
// node's own publication coming back (self, the node's own reply or, on the
// sequencer, its own request). Only the sequencer's reply collector uses
// replies.
func isVerifySubscriptionReplyOrEcho(self peer.ID, msg *AVCStruct.GossipMessage) bool {
	if msg.Data == nil || msg.Data.ACK == nil || msg.Data.ACK.Stage != config.Type_VerifySubscription {
		return false
	}
	return msg.Sender == self || msg.Data.Message == verifySubscriptionReply
}
