package MessagePassing

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"gossipnode/AVC/BFT/bft"
	"gossipnode/AVC/BuddyNodes/MessagePassing/BLS_Signer"
	"gossipnode/AVC/BuddyNodes/MessagePassing/Service"
	"gossipnode/AVC/BuddyNodes/MessagePassing/Structs"
	"gossipnode/AVC/BuddyNodes/common"
	"gossipnode/Sequencer/Triggers/Maps"
	"gossipnode/config"
	GRO "gossipnode/config/GRO"
	AVCStruct "gossipnode/config/PubSubMessages"
	"gossipnode/explorer/lifecycle"
	"gossipnode/internal/sequencerid"
	"gossipnode/internal/streamread"
	"gossipnode/metrics"

	avcvotes "github.com/JupiterMetaLabs/avc/crdt/votes"
	"github.com/JupiterMetaLabs/goroutine-orchestrator/manager/local"
	"github.com/JupiterMetaLabs/ion"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/rs/zerolog/log"
	"go.opentelemetry.io/otel/attribute"
)

// BFTContext holds the context for a BFT consensus round
type BFTContext struct {
	Round           uint64
	BlockHash       string
	AllBuddies      []bft.BuddyInput
	SequencerPeerID string
	GossipsubTopic  string
}

// ListenerHandler handles incoming messages on the SubmitMessageProtocol
// This handler processes subscription requests, vote submissions, and subscription responses
type ListenerHandler struct {
	responseHandler AVCStruct.ResponseHandler

	// BFT context storage (keyed by round-blockHash)
	bftContextMutex sync.RWMutex
	bftContexts     map[string]*BFTContext

	// Sequencer peer ID storage
	sequencerPeerID string
	sequencerMutex  sync.RWMutex
}

// writeRawError writes a plain JSON error string to the stream followed by the
// protocol delimiter, then half-closes the write side.
// It MUST be used instead of the message builder for error paths because
// peer.ID values contain raw multihash bytes that are not valid UTF-8.
// json.Marshal on any struct embedding a peer.ID will fail silently and write
// nothing, leaving the remote side with a bare EOF.
func writeRawError(s network.Stream, jsonErr string, delimiter byte) {
	payload := jsonErr + string(rune(delimiter))
	_, _ = s.Write([]byte(payload))
	_ = s.CloseWrite()
}

// NewListenerHandler creates a new ListenerHandler instance
func NewListenerHandler(responseHandler AVCStruct.ResponseHandler) *ListenerHandler {
	return &ListenerHandler{
		responseHandler: responseHandler,
		bftContexts:     make(map[string]*BFTContext),
	}
}

// HandleSubmitMessageStream processes incoming messages on the SubmitMessageProtocol
// This is the main entry point for handling subscription requests, votes, and responses
// Note: Stream is explicitly closed via defer to prevent resource leaks (MaxStream exhaustion).
//
//jmdn:hotpath
func (lh *ListenerHandler) HandleSubmitMessageStream(logger_ctx context.Context, s network.Stream) {
	// Record trace span and close it
	spanCtx, span := logger().Tracer("MessagePassing").Start(logger_ctx, "MessagePassing.HandleSubmitMessageStream")
	defer span.End()

	startTime := time.Now().UTC()
	remotePeer := s.Conn().RemotePeer()
	span.SetAttributes(
		attribute.String("remote_peer_id", remotePeer.String()),
	)
	// Ensure stream is closed to prevent resource leaks
	defer s.Close()

	logger().Debug(spanCtx, "ListenerHandler.HandleSubmitMessageStream CALLED",
		ion.String("remote_peer_id", remotePeer.String()),
		ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
		ion.String("log_file", LOG_FILE),
		ion.String("topic", TOPIC),
		ion.String("function", "MessagePassing.HandleSubmitMessageStream"))

	raw, err := streamread.Frame(s, config.Delimiter, streamread.DefaultMaxBytes, streamread.DefaultTimeout)
	msg := string(raw)
	if err != nil {
		span.RecordError(err)
		span.SetAttributes(attribute.String("status", "read_error"))
		duration := time.Since(startTime).Seconds()
		span.SetAttributes(attribute.Float64("duration", duration))
		logger().Error(spanCtx, "Error reading message from peer",
			err,
			ion.String("remote_peer_id", remotePeer.String()),
			ion.String("message", msg),
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("log_file", LOG_FILE),
			ion.String("topic", TOPIC),
			ion.String("function", "MessagePassing.HandleSubmitMessageStream"))
		return
	}

	span.SetAttributes(attribute.String("message_received", "true"), attribute.Int("message_length", len(msg)))

	logger().Debug(spanCtx, "Raw message received",
		ion.String("remote_peer_id", remotePeer.String()),
		ion.String("message", msg),
		ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
		ion.String("log_file", LOG_FILE),
		ion.String("topic", TOPIC),
		ion.String("function", "MessagePassing.HandleSubmitMessageStream"))

	message := AVCStruct.NewMessageBuilder(nil).DeferenceMessage(msg)
	if message == nil {
		span.RecordError(fmt.Errorf("failed to parse message"))
		span.SetAttributes(attribute.String("status", "parse_failed"))
		duration := time.Since(startTime).Seconds()
		span.SetAttributes(attribute.Float64("duration", duration))
		logger().Error(spanCtx, "Failed to parse message - malformed JSON or invalid structure",
			fmt.Errorf("failed to parse message"),
			ion.String("remote_peer_id", remotePeer.String()),
			ion.String("message", msg),
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("log_file", LOG_FILE),
			ion.String("topic", TOPIC),
			ion.String("function", "MessagePassing.HandleSubmitMessageStream"))
		return
	}

	logger().Debug(spanCtx, "Received submit message from peer",
		ion.String("remote_peer_id", remotePeer.String()),
		ion.String("message", msg),
		ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
		ion.String("log_file", LOG_FILE),
		ion.String("topic", TOPIC),
		ion.String("function", "MessagePassing.HandleSubmitMessageStream"))

	// Check if ACK is not nil before accessing it
	if message.GetACK() == nil {
		span.RecordError(fmt.Errorf("received message with nil ACK"))
		span.SetAttributes(attribute.String("status", "nil_ack"))
		duration := time.Since(startTime).Seconds()
		span.SetAttributes(attribute.Float64("duration", duration))
		logger().Error(spanCtx, "Received message with nil ACK",
			fmt.Errorf("received message with nil ACK"),
			ion.String("remote_peer_id", remotePeer.String()),
			ion.String("message", msg),
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("log_file", LOG_FILE),
			ion.String("topic", TOPIC),
			ion.String("function", "MessagePassing.HandleSubmitMessageStream"))
		return
	}

	ackStage := message.GetACK().GetStage()
	span.SetAttributes(attribute.String("ack_stage", ackStage))

	logger().Debug(spanCtx, "ACK Stage",
		ion.String("stage", ackStage),
		ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
		ion.String("log_file", LOG_FILE),
		ion.String("topic", TOPIC),
		ion.String("function", "MessagePassing.HandleSubmitMessageStream"))

	// Route message based on ACK stage
	switch ackStage {
	case config.Type_BFTRequest:
		logger().Info(spanCtx, "Handling Type_BFTRequest", //hotpath:ok once per round
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("log_file", LOG_FILE),
			ion.String("topic", TOPIC),
			ion.String("function", "MessagePassing.HandleSubmitMessageStream"))
		lh.handleBFTRequest(spanCtx, s, message)
		defer s.Close()
	case config.Type_SubmitVote:
		logger().Debug(spanCtx, "Handling Type_SubmitVote",
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("log_file", LOG_FILE),
			ion.String("topic", TOPIC),
			ion.String("function", "MessagePassing.HandleSubmitMessageStream"))
		lh.handleSubmitVote(spanCtx, s, message)
		defer s.Close()
	case config.Type_AskForSubscription:
		logger().Info(spanCtx, "Handling Type_AskForSubscription", //hotpath:ok once per round
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("log_file", LOG_FILE),
			ion.String("topic", TOPIC),
			ion.String("function", "MessagePassing.HandleSubmitMessageStream"))
		lh.handleAskForSubscription(spanCtx, s, message)
	case config.Type_SubscriptionResponse:
		logger().Debug(spanCtx, "Handling Type_SubscriptionResponse",
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("log_file", LOG_FILE),
			ion.String("topic", TOPIC),
			ion.String("function", "MessagePassing.HandleSubmitMessageStream"))
		lh.handleSubscriptionResponse(spanCtx, s, message)
		defer s.Close()
	case config.Type_VoteResult:
		logger().Debug(spanCtx, "Handling Type_VoteResult",
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("log_file", LOG_FILE),
			ion.String("topic", TOPIC),
			ion.String("function", "MessagePassing.HandleSubmitMessageStream"))
		lh.handleVoteResultRequest(spanCtx, s, message)
		defer s.Close()
	default:
		span.SetAttributes(attribute.String("status", "unknown_message_type"))
		logger().Error(spanCtx, "Unknown message type",
			fmt.Errorf("unknown message type: %s", ackStage),
			ion.String("remote_peer_id", remotePeer.String()),
			ion.String("ack_stage", ackStage),
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("log_file", LOG_FILE),
			ion.String("topic", TOPIC),
			ion.String("function", "MessagePassing.HandleSubmitMessageStream"))
		defer s.Close()
	}

	duration := time.Since(startTime).Seconds()
	span.SetAttributes(attribute.Float64("duration", duration), attribute.String("status", "success"))
}

// handleBFTRequest processes BFT consensus request from Sequencer
//
//jmdn:hotpath
func (lh *ListenerHandler) handleBFTRequest(logger_ctx context.Context, s network.Stream, message *AVCStruct.Message) {
	// Record trace span and close it
	bftRequestSpanCtx, bftRequestSpan := logger().Tracer("MessagePassing").Start(logger_ctx, "MessagePassing.handleBFTRequest")
	defer bftRequestSpan.End()

	startTime := time.Now().UTC()
	remotePeer := s.Conn().RemotePeer()
	bftRequestSpan.SetAttributes(attribute.String("remote_peer_id", remotePeer.String()))

	// H5 (2026-10-22 audit): only the sequencer may start a BFT round here.
	// Without this, any peer could open channels and register keys, and would
	// be recorded as this listener's sequencer below.
	if ok, _ := sequencerid.AuthorizeSender(remotePeer.String(), true); !ok {
		bftRequestSpan.SetAttributes(attribute.String("status", "sender_not_sequencer"))
		logger().Warn(bftRequestSpanCtx, "Dropping BFT request not sent by the sequencer",
			ion.String("remote_peer_id", remotePeer.String()),
			ion.String("function", "MessagePassing.handleBFTRequest"))
		return
	}

	if ListenerHandlerLocal == nil {
		var err error
		ListenerHandlerLocal, err = common.InitializeGRO(GRO.HandleBFTRequestLocal)
		if err != nil {
			bftRequestSpan.RecordError(err)
			bftRequestSpan.SetAttributes(attribute.String("status", "init_failed"))
			duration := time.Since(startTime).Seconds()
			bftRequestSpan.SetAttributes(attribute.Float64("duration", duration))
			logger().Error(bftRequestSpanCtx, "Failed to initialize ListenerHandler local manager",
				err,
				ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
				ion.String("log_file", LOG_FILE),
				ion.String("topic", TOPIC),
				ion.String("function", "MessagePassing.handleBFTRequest"))
			return
		}
	}

	logger().Info(bftRequestSpanCtx, "Received BFT request from Sequencer", //hotpath:ok once per round
		ion.String("remote_peer_id", remotePeer.String()),
		ion.String("message", message.Message),
		ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
		ion.String("log_file", LOG_FILE),
		ion.String("topic", TOPIC),
		ion.String("function", "MessagePassing.handleBFTRequest"))

	// Store Sequencer peer ID
	lh.sequencerMutex.Lock()
	lh.sequencerPeerID = s.Conn().RemotePeer().String()
	lh.sequencerMutex.Unlock()

	// Parse BFT request
	var requestData struct {
		Round          uint64 `json:"round"`
		BlockHash      string `json:"block_hash"`
		GossipsubTopic string `json:"gossipsub_topic"`
		AllBuddies     []struct {
			ID         string `json:"id"`
			Decision   string `json:"decision"`
			PublicKey  []byte `json:"public_key"`
			PrivateKey []byte `json:"private_key,omitempty"`
		} `json:"all_buddies"`
	}

	if err := json.Unmarshal([]byte(message.Message), &requestData); err != nil {
		bftRequestSpan.RecordError(err)
		bftRequestSpan.SetAttributes(attribute.String("status", "parse_failed"))
		duration := time.Since(startTime).Seconds()
		bftRequestSpan.SetAttributes(attribute.Float64("duration", duration))
		logger().Error(bftRequestSpanCtx, "Failed to parse BFT request",
			err,
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("log_file", LOG_FILE),
			ion.String("topic", TOPIC),
			ion.String("function", "MessagePassing.handleBFTRequest"))
		return
	}

	bftRequestSpan.SetAttributes(
		attribute.Int64("round", int64(requestData.Round)),
		attribute.String("block_hash", requestData.BlockHash),
		attribute.String("gossipsub_topic", requestData.GossipsubTopic),
		attribute.Int("buddy_count", len(requestData.AllBuddies)),
	)

	// Get listener node
	listenerNode := AVCStruct.NewGlobalVariables().Get_ForListner()
	if listenerNode == nil {
		bftRequestSpan.RecordError(fmt.Errorf("listener node not initialized"))
		bftRequestSpan.SetAttributes(attribute.String("status", "node_not_initialized"))
		duration := time.Since(startTime).Seconds()
		bftRequestSpan.SetAttributes(attribute.Float64("duration", duration))
		logger().Error(bftRequestSpanCtx, "Listener node not initialized",
			fmt.Errorf("listener node not initialized"),
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("log_file", LOG_FILE),
			ion.String("topic", TOPIC),
			ion.String("function", "MessagePassing.handleBFTRequest"))
		return
	}

	myBuddyID := listenerNode.PeerID.String()
	bftRequestSpan.SetAttributes(attribute.String("my_buddy_id", myBuddyID))

	// Check if I'm in the buddy list
	amIaBuddy := false
	buddies := make([]bft.BuddyInput, 0)

	for _, buddy := range requestData.AllBuddies {
		decision := bft.Accept
		if buddy.Decision == "REJECT" {
			decision = bft.Reject
		}

		buddyInput := bft.BuddyInput{
			ID:         buddy.ID,
			Decision:   decision,
			PublicKey:  buddy.PublicKey,
			PrivateKey: nil,
		}

		if buddy.ID == myBuddyID {
			amIaBuddy = true
			buddyInput.PrivateKey = buddy.PrivateKey
			bftRequestSpan.SetAttributes(attribute.String("my_decision", string(decision)))
			logger().Info(bftRequestSpanCtx, "I am in the buddy list! My decision", //hotpath:ok once per round
				ion.String("decision", string(decision)),
				ion.String("my_buddy_id", myBuddyID),
				ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
				ion.String("log_file", LOG_FILE),
				ion.String("topic", TOPIC),
				ion.String("function", "MessagePassing.handleBFTRequest"))
		}

		buddies = append(buddies, buddyInput)
	}

	bftRequestSpan.SetAttributes(attribute.Bool("am_i_buddy", amIaBuddy))

	if !amIaBuddy {
		bftRequestSpan.SetAttributes(attribute.String("status", "not_in_buddy_list"))
		duration := time.Since(startTime).Seconds()
		bftRequestSpan.SetAttributes(attribute.Float64("duration", duration))
		logger().Error(bftRequestSpanCtx, "I'm not in the buddy list for this round - skipping",
			fmt.Errorf("not in buddy list"),
			ion.String("my_buddy_id", myBuddyID),
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("log_file", LOG_FILE),
			ion.String("topic", TOPIC),
			ion.String("function", "MessagePassing.handleBFTRequest"))
		return
	}

	// Store BFT context
	contextKey := fmt.Sprintf("%d-%s", requestData.Round, requestData.BlockHash)
	lh.bftContextMutex.Lock()
	lh.bftContexts[contextKey] = &BFTContext{
		Round:           requestData.Round,
		BlockHash:       requestData.BlockHash,
		AllBuddies:      buddies,
		SequencerPeerID: s.Conn().RemotePeer().String(),
		GossipsubTopic:  requestData.GossipsubTopic,
	}
	lh.bftContextMutex.Unlock()

	logger().Debug(bftRequestSpanCtx, "BFT context stored for round",
		ion.Int64("round", int64(requestData.Round)),
		ion.String("block_hash", requestData.BlockHash),
		ion.String("context_key", contextKey),
		ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
		ion.String("log_file", LOG_FILE),
		ion.String("topic", TOPIC),
		ion.String("function", "MessagePassing.handleBFTRequest"))

	// Send acknowledgment back to Sequencer
	lh.sendBFTAcknowledgment(bftRequestSpanCtx, s, requestData.Round, requestData.BlockHash, true)

	// Start BFT consensus in background
	ListenerHandlerLocal.Go(GRO.BFTConsensusThread, func(ctx context.Context) error {
		lh.runBFTConsensusFlow(bftRequestSpanCtx, contextKey)
		return nil
	})

	duration := time.Since(startTime).Seconds()
	bftRequestSpan.SetAttributes(attribute.Float64("duration", duration), attribute.String("status", "success"))
}

// sendBFTAcknowledgment sends ACK back to Sequencer
func (lh *ListenerHandler) sendBFTAcknowledgment(logger_ctx context.Context, s network.Stream, round uint64, blockHash string, accepted bool) {
	ackSpanCtx, ackSpan := logger().Tracer("MessagePassing").Start(logger_ctx, "MessagePassing.sendBFTAcknowledgment")
	defer ackSpan.End()

	startTime := time.Now().UTC()
	ackSpan.SetAttributes(
		attribute.Int64("round", int64(round)),
		attribute.String("block_hash", blockHash),
		attribute.Bool("accepted", accepted),
	)

	listenerNode := AVCStruct.NewGlobalVariables().Get_ForListner()
	if listenerNode == nil {
		ackSpan.RecordError(fmt.Errorf("listener node not initialized"))
		ackSpan.SetAttributes(attribute.String("status", "node_not_initialized"))
		duration := time.Since(startTime).Seconds()
		ackSpan.SetAttributes(attribute.Float64("duration", duration))
		return
	}

	ackData := map[string]interface{}{
		"round":      round,
		"block_hash": blockHash,
		"accepted":   accepted,
		"buddy_id":   listenerNode.PeerID.String(),
		"message":    "BFT request accepted, starting consensus",
	}

	ackJSON, _ := json.Marshal(ackData)

	ack := AVCStruct.NewACKBuilder().
		True_ACK_Message(listenerNode.PeerID, config.Type_ACK_True)

	response := AVCStruct.NewMessageBuilder(nil).
		SetSender(listenerNode.PeerID).
		SetMessage(string(ackJSON)).
		SetTimestamp(time.Now().UTC().Unix()).
		SetACK(ack)

	responseBytes, err := json.Marshal(response)
	if err != nil {
		ackSpan.RecordError(err)
		ackSpan.SetAttributes(attribute.String("status", "marshal_failed"))
		duration := time.Since(startTime).Seconds()
		ackSpan.SetAttributes(attribute.Float64("duration", duration))
		return
	}

	_, err = s.Write([]byte(string(responseBytes) + string(rune(config.Delimiter))))
	if err != nil {
		ackSpan.RecordError(err)
		ackSpan.SetAttributes(attribute.String("status", "write_failed"))
		duration := time.Since(startTime).Seconds()
		ackSpan.SetAttributes(attribute.Float64("duration", duration))
		return
	}

	duration := time.Since(startTime).Seconds()
	ackSpan.SetAttributes(attribute.Float64("duration", duration), attribute.String("status", "success"))
	logger().Info(ackSpanCtx, "Sent BFT acknowledgment to Sequencer",
		ion.Int64("round", int64(round)),
		ion.String("block_hash", blockHash),
		ion.Bool("accepted", accepted),
		ion.Float64("duration", duration),
		ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
		ion.String("log_file", LOG_FILE),
		ion.String("topic", TOPIC),
		ion.String("function", "MessagePassing.sendBFTAcknowledgment"))
}

// runBFTConsensusFlow executes the full BFT consensus flow
func (lh *ListenerHandler) runBFTConsensusFlow(logger_ctx context.Context, contextKey string) {
	// Record trace span and close it
	consensusSpanCtx, consensusSpan := logger().Tracer("MessagePassing").Start(logger_ctx, "MessagePassing.runBFTConsensusFlow")
	defer consensusSpan.End()

	startTime := time.Now().UTC()
	consensusSpan.SetAttributes(attribute.String("context_key", contextKey))

	logger().Info(consensusSpanCtx, "Starting BFT consensus flow",
		ion.String("context_key", contextKey),
		ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
		ion.String("log_file", LOG_FILE),
		ion.String("topic", TOPIC),
		ion.String("function", "MessagePassing.runBFTConsensusFlow"))

	// Retrieve BFT context
	lh.bftContextMutex.RLock()
	bftCtx, exists := lh.bftContexts[contextKey]
	lh.bftContextMutex.RUnlock()

	if !exists {
		consensusSpan.RecordError(fmt.Errorf("BFT context not found"))
		consensusSpan.SetAttributes(attribute.String("status", "context_not_found"))
		duration := time.Since(startTime).Seconds()
		consensusSpan.SetAttributes(attribute.Float64("duration", duration))
		logger().Error(consensusSpanCtx, "BFT context not found for key",
			fmt.Errorf("BFT context not found for key: %s", contextKey),
			ion.String("context_key", contextKey),
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("log_file", LOG_FILE),
			ion.String("topic", TOPIC),
			ion.String("function", "MessagePassing.runBFTConsensusFlow"))
		return
	}

	consensusSpan.SetAttributes(
		attribute.Int64("round", int64(bftCtx.Round)),
		attribute.String("block_hash", bftCtx.BlockHash),
		attribute.Int("buddy_count", len(bftCtx.AllBuddies)),
		attribute.String("gossipsub_topic", bftCtx.GossipsubTopic),
		attribute.String("sequencer_peer_id", bftCtx.SequencerPeerID),
	)

	logger().Info(consensusSpanCtx, "BFT context retrieved",
		ion.Int64("round", int64(bftCtx.Round)),
		ion.String("block_hash", bftCtx.BlockHash),
		ion.Int("buddy_count", len(bftCtx.AllBuddies)),
		ion.String("gossipsub_topic", bftCtx.GossipsubTopic),
		ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
		ion.String("log_file", LOG_FILE),
		ion.String("topic", TOPIC),
		ion.String("function", "MessagePassing.runBFTConsensusFlow"))

	// Get listener node
	listenerNode := AVCStruct.NewGlobalVariables().Get_ForListner()
	if listenerNode == nil {
		consensusSpan.RecordError(fmt.Errorf("listener node not initialized"))
		consensusSpan.SetAttributes(attribute.String("status", "node_not_initialized"))
		duration := time.Since(startTime).Seconds()
		consensusSpan.SetAttributes(attribute.Float64("duration", duration))
		logger().Error(consensusSpanCtx, "Listener node not initialized",
			fmt.Errorf("listener node not initialized"),
			ion.String("context_key", contextKey),
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("log_file", LOG_FILE),
			ion.String("topic", TOPIC),
			ion.String("function", "MessagePassing.runBFTConsensusFlow"))
		return
	}

	// Get PubSub node
	pubSubNode := AVCStruct.NewGlobalVariables().Get_PubSubNode()
	if pubSubNode == nil || pubSubNode.PubSub == nil {
		consensusSpan.RecordError(fmt.Errorf("pubsub node not initialized"))
		consensusSpan.SetAttributes(attribute.String("status", "pubsub_not_initialized"))
		duration := time.Since(startTime).Seconds()
		consensusSpan.SetAttributes(attribute.Float64("duration", duration))
		logger().Error(consensusSpanCtx, "PubSub node not initialized",
			fmt.Errorf("pubsub node not initialized"),
			ion.String("context_key", contextKey),
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("log_file", LOG_FILE),
			ion.String("topic", TOPIC),
			ion.String("function", "MessagePassing.runBFTConsensusFlow"))
		return
	}

	myBuddyID := listenerNode.PeerID.String()
	consensusSpan.SetAttributes(attribute.String("my_buddy_id", myBuddyID))

	// Create BFT engine with UPDATED config including activity-based settings
	bftConfig := bft.DefaultConfig()
	bftConfig.PrepareTimeout = 15 * time.Second
	bftConfig.CommitTimeout = 15 * time.Second
	bftConfig.InactivityTimeout = 5 * time.Second // 5 seconds of silence

	consensusSpan.SetAttributes(
		attribute.Float64("prepare_timeout_seconds", bftConfig.PrepareTimeout.Seconds()),
		attribute.Float64("commit_timeout_seconds", bftConfig.CommitTimeout.Seconds()),
		attribute.Float64("inactivity_timeout_seconds", bftConfig.InactivityTimeout.Seconds()),
	)

	logger().Info(consensusSpanCtx, "BFT Config",
		ion.Float64("prepare_timeout_seconds", bftConfig.PrepareTimeout.Seconds()),
		ion.Float64("commit_timeout_seconds", bftConfig.CommitTimeout.Seconds()),
		ion.Float64("inactivity_timeout_seconds", bftConfig.InactivityTimeout.Seconds()),
		ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
		ion.String("log_file", LOG_FILE),
		ion.String("topic", TOPIC),
		ion.String("function", "MessagePassing.runBFTConsensusFlow"))

	bftEngine := bft.New(bftConfig)

	// Create BFT adapter
	ctx := consensusSpanCtx
	adapter, err := bft.NewBFTPubSubAdapter(
		ctx,
		pubSubNode.PubSub,
		bftEngine,
		bftCtx.GossipsubTopic,
	)
	if err != nil {
		consensusSpan.RecordError(err)
		consensusSpan.SetAttributes(attribute.String("status", "adapter_creation_failed"))
		duration := time.Since(startTime).Seconds()
		consensusSpan.SetAttributes(attribute.Float64("duration", duration))
		logger().Error(consensusSpanCtx, "Failed to create BFT adapter",
			err,
			ion.String("context_key", contextKey),
			ion.String("gossipsub_topic", bftCtx.GossipsubTopic),
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("log_file", LOG_FILE),
			ion.String("topic", TOPIC),
			ion.String("function", "MessagePassing.runBFTConsensusFlow"))
		lh.sendBFTResultToSequencer(consensusSpanCtx, bftCtx.Round, bftCtx.BlockHash, myBuddyID, false, "REJECT", fmt.Sprintf("Failed to create adapter: %v", err))
		return
	}
	defer adapter.Close()

	logger().Info(consensusSpanCtx, "BFT adapter created successfully",
		ion.String("context_key", contextKey),
		ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
		ion.String("log_file", LOG_FILE),
		ion.String("topic", TOPIC),
		ion.String("function", "MessagePassing.runBFTConsensusFlow"))

	// Small delay to ensure all buddies are ready
	time.Sleep(2 * time.Second)

	// Run BFT consensus
	logger().Info(consensusSpanCtx, "Running BFT consensus",
		ion.String("context_key", contextKey),
		ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
		ion.String("log_file", LOG_FILE),
		ion.String("topic", TOPIC),
		ion.String("function", "MessagePassing.runBFTConsensusFlow"))

	consensusStartTime := time.Now().UTC()
	result, err := adapter.ProposeConsensus(
		ctx,
		bftCtx.Round,
		bftCtx.BlockHash,
		myBuddyID,
		bftCtx.AllBuddies,
	)

	if err != nil {
		consensusSpan.RecordError(err)
		consensusSpan.SetAttributes(attribute.String("status", "consensus_failed"))
		consensusDuration := time.Since(consensusStartTime).Seconds()
		consensusSpan.SetAttributes(attribute.Float64("consensus_duration", consensusDuration))
		duration := time.Since(startTime).Seconds()
		consensusSpan.SetAttributes(attribute.Float64("duration", duration))
		logger().Error(consensusSpanCtx, "BFT consensus failed",
			err,
			ion.String("context_key", contextKey),
			ion.Float64("consensus_duration", consensusDuration),
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("log_file", LOG_FILE),
			ion.String("topic", TOPIC),
			ion.String("function", "MessagePassing.runBFTConsensusFlow"))
		lh.sendBFTResultToSequencer(consensusSpanCtx, bftCtx.Round, bftCtx.BlockHash, myBuddyID, false, "REJECT", fmt.Sprintf("Consensus failed: %v", err))
		return
	}

	consensusDuration := time.Since(consensusStartTime).Seconds()
	consensusSpan.SetAttributes(
		attribute.Bool("consensus_success", result.Success),
		attribute.String("consensus_decision", string(result.Decision)),
		attribute.Bool("block_accepted", result.BlockAccepted),
		attribute.Float64("consensus_duration", consensusDuration),
		attribute.Int("prepare_count", result.PrepareCount),
		attribute.Int("commit_count", result.CommitCount),
		attribute.Int("byzantine_count", len(result.ByzantineDetected)),
	)

	if len(result.ByzantineDetected) > 0 {
		consensusSpan.SetAttributes(attribute.String("byzantine_nodes", fmt.Sprintf("%v", result.ByzantineDetected)))
	}

	logger().Info(consensusSpanCtx, "BFT consensus completed successfully",
		ion.Bool("success", result.Success),
		ion.String("decision", string(result.Decision)),
		ion.Bool("block_accepted", result.BlockAccepted),
		ion.Float64("consensus_duration", consensusDuration),
		ion.Int("prepare_count", result.PrepareCount),
		ion.Int("commit_count", result.CommitCount),
		ion.Int("byzantine_count", len(result.ByzantineDetected)),
		ion.String("context_key", contextKey),
		ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
		ion.String("log_file", LOG_FILE),
		ion.String("topic", TOPIC),
		ion.String("function", "MessagePassing.runBFTConsensusFlow"))

	// Send result to Sequencer
	lh.sendBFTResultToSequencer(
		consensusSpanCtx,
		bftCtx.Round,
		bftCtx.BlockHash,
		myBuddyID,
		result.Success,
		string(result.Decision),
		result.FailureReason,
	)

	// Cleanup context
	lh.bftContextMutex.Lock()
	delete(lh.bftContexts, contextKey)
	lh.bftContextMutex.Unlock()

	duration := time.Since(startTime).Seconds()
	consensusSpan.SetAttributes(attribute.Float64("duration", duration), attribute.String("status", "success"))
}

// sendBFTResultToSequencer reports BFT consensus result back to Sequencer
func (lh *ListenerHandler) sendBFTResultToSequencer(
	logger_ctx context.Context,
	round uint64,
	blockHash string,
	buddyID string,
	success bool,
	decision string,
	failureReason string,
) {
	// Record trace span and close it
	resultSpanCtx, resultSpan := logger().Tracer("MessagePassing").Start(logger_ctx, "MessagePassing.sendBFTResultToSequencer")
	defer resultSpan.End()

	startTime := time.Now().UTC()
	resultSpan.SetAttributes(
		attribute.Int64("round", int64(round)),
		attribute.String("block_hash", blockHash),
		attribute.String("buddy_id", buddyID),
		attribute.Bool("success", success),
		attribute.String("decision", decision),
	)

	if failureReason != "" {
		resultSpan.SetAttributes(attribute.String("failure_reason", failureReason))
	}

	logger().Info(resultSpanCtx, "Sending BFT result to Sequencer",
		ion.Int64("round", int64(round)),
		ion.String("block_hash", blockHash),
		ion.String("buddy_id", buddyID),
		ion.Bool("success", success),
		ion.String("decision", decision),
		ion.String("failure_reason", failureReason),
		ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
		ion.String("log_file", LOG_FILE),
		ion.String("topic", TOPIC),
		ion.String("function", "MessagePassing.sendBFTResultToSequencer"))

	// Get listener node
	listenerNode := AVCStruct.NewGlobalVariables().Get_ForListner()
	if listenerNode == nil {
		resultSpan.RecordError(fmt.Errorf("listener node not initialized"))
		resultSpan.SetAttributes(attribute.String("status", "node_not_initialized"))
		duration := time.Since(startTime).Seconds()
		resultSpan.SetAttributes(attribute.Float64("duration", duration))
		logger().Error(resultSpanCtx, "Listener node not initialized",
			fmt.Errorf("listener node not initialized"),
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("log_file", LOG_FILE),
			ion.String("topic", TOPIC),
			ion.String("function", "MessagePassing.sendBFTResultToSequencer"))
		return
	}

	// Get Sequencer peer ID
	lh.sequencerMutex.RLock()
	sequencerPeerIDStr := lh.sequencerPeerID
	lh.sequencerMutex.RUnlock()

	if sequencerPeerIDStr == "" {
		resultSpan.RecordError(fmt.Errorf("sequencer peer ID not found"))
		resultSpan.SetAttributes(attribute.String("status", "sequencer_id_not_found"))
		duration := time.Since(startTime).Seconds()
		resultSpan.SetAttributes(attribute.Float64("duration", duration))
		logger().Error(resultSpanCtx, "Sequencer peer ID not found",
			fmt.Errorf("sequencer peer ID not found"),
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("log_file", LOG_FILE),
			ion.String("topic", TOPIC),
			ion.String("function", "MessagePassing.sendBFTResultToSequencer"))
		return
	}

	resultSpan.SetAttributes(attribute.String("sequencer_peer_id", sequencerPeerIDStr))

	// Derive vote from decision and prepare BLS signature over blockHash
	var vote int8 = -1
	if success && decision == "ACCEPT" {
		vote = 1
	}
	resultSpan.SetAttributes(attribute.Int("vote", int(vote)))

	// Create result message (include BLS payload)
	resultData := map[string]interface{}{
		"round":          round,
		"block_hash":     blockHash,
		"buddy_id":       buddyID,
		"success":        success,
		"decision":       decision,
		"block_accepted": success && decision == "ACCEPT",
		"failure_reason": failureReason,
		"timestamp":      time.Now().UTC().Unix(),
		"vote":           vote,
	}
	resultJSON, err := json.Marshal(resultData)
	if err != nil {
		resultSpan.RecordError(err)
		resultSpan.SetAttributes(attribute.String("status", "marshal_failed"))
		duration := time.Since(startTime).Seconds()
		resultSpan.SetAttributes(attribute.Float64("duration", duration))
		logger().Error(resultSpanCtx, "Failed to marshal result",
			err,
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("log_file", LOG_FILE),
			ion.String("topic", TOPIC),
			ion.String("function", "MessagePassing.sendBFTResultToSequencer"))
		return
	}

	// Create ACK for BFT result
	ack := AVCStruct.NewACKBuilder().
		SetTrueStatus().
		SetPeerID(listenerNode.PeerID).
		SetStage(config.Type_BFTResult)

	// Create message
	message := AVCStruct.NewMessageBuilder(nil).
		SetSender(listenerNode.PeerID).
		SetMessage(string(resultJSON)).
		SetTimestamp(time.Now().UTC().Unix()).
		SetACK(ack)

	// Decode Sequencer peer ID
	sequencerPeerID, err := peer.Decode(sequencerPeerIDStr)
	if err != nil {
		resultSpan.RecordError(err)
		resultSpan.SetAttributes(attribute.String("status", "decode_failed"))
		duration := time.Since(startTime).Seconds()
		resultSpan.SetAttributes(attribute.Float64("duration", duration))
		logger().Error(resultSpanCtx, "Failed to decode sequencer peer ID",
			err,
			ion.String("sequencer_peer_id", sequencerPeerIDStr),
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("log_file", LOG_FILE),
			ion.String("topic", TOPIC),
			ion.String("function", "MessagePassing.sendBFTResultToSequencer"))
		return
	}

	// Open stream to Sequencer
	stream, err := listenerNode.Host.NewStream(
		resultSpanCtx,
		sequencerPeerID,
		config.BuddyNodesMessageProtocol,
	)
	if err != nil {
		resultSpan.RecordError(err)
		resultSpan.SetAttributes(attribute.String("status", "stream_open_failed"))
		duration := time.Since(startTime).Seconds()
		resultSpan.SetAttributes(attribute.Float64("duration", duration))
		logger().Error(resultSpanCtx, "Failed to open stream to Sequencer",
			err,
			ion.String("sequencer_peer_id", sequencerPeerIDStr),
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("log_file", LOG_FILE),
			ion.String("topic", TOPIC),
			ion.String("function", "MessagePassing.sendBFTResultToSequencer"))
		return
	}
	defer stream.Close()

	// Send message
	messageBytes, err := json.Marshal(message)
	if err != nil {
		resultSpan.RecordError(err)
		resultSpan.SetAttributes(attribute.String("status", "message_marshal_failed"))
		duration := time.Since(startTime).Seconds()
		resultSpan.SetAttributes(attribute.Float64("duration", duration))
		return
	}

	_, err = stream.Write([]byte(string(messageBytes) + string(rune(config.Delimiter))))
	if err != nil {
		resultSpan.RecordError(err)
		resultSpan.SetAttributes(attribute.String("status", "write_failed"))
		duration := time.Since(startTime).Seconds()
		resultSpan.SetAttributes(attribute.Float64("duration", duration))
		logger().Error(resultSpanCtx, "Failed to send result to Sequencer",
			err,
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("log_file", LOG_FILE),
			ion.String("topic", TOPIC),
			ion.String("function", "MessagePassing.sendBFTResultToSequencer"))
		return
	}

	duration := time.Since(startTime).Seconds()
	resultSpan.SetAttributes(attribute.Float64("duration", duration), attribute.String("status", "success"))
	logger().Info(resultSpanCtx, "Successfully sent BFT result to Sequencer",
		ion.Int64("round", int64(round)),
		ion.String("decision", decision),
		ion.Bool("success", success),
		ion.Float64("duration", duration),
		ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
		ion.String("log_file", LOG_FILE),
		ion.String("topic", TOPIC),
		ion.String("function", "MessagePassing.sendBFTResultToSequencer"))
}

// handleSubmitVote processes vote submission messages
//
//jmdn:hotpath
func (lh *ListenerHandler) handleSubmitVote(logger_ctx context.Context, s network.Stream, message *AVCStruct.Message) {
	// Record trace span and close it
	voteSpanCtx, voteSpan := logger().Tracer("MessagePassing").Start(logger_ctx, "MessagePassing.handleSubmitVote")
	defer voteSpan.End()

	startTime := time.Now().UTC()
	remotePeer := s.Conn().RemotePeer()
	voteSpan.SetAttributes(attribute.String("remote_peer_id", remotePeer.String()))

	logger().Debug(voteSpanCtx, "Received submit vote from peer",
		ion.String("remote_peer_id", remotePeer.String()),
		ion.String("message", message.Message),
		ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
		ion.String("log_file", LOG_FILE),
		ion.String("topic", TOPIC),
		ion.String("function", "MessagePassing.handleSubmitVote"))

	// Check if PubSubNode and ForListner are initialized
	pubSubNode := AVCStruct.NewGlobalVariables().Get_PubSubNode()
	listenerNode := AVCStruct.NewGlobalVariables().Get_ForListner()

	// Initialize PubSub node if not already done
	if pubSubNode == nil || pubSubNode.PubSub == nil {
		logger().Info(voteSpanCtx, "Initializing PubSub_BuddyNode for vote submission", //hotpath:ok once per process (first vote only)
			ion.String("remote_peer_id", remotePeer.String()),
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("log_file", LOG_FILE),
			ion.String("topic", TOPIC),
			ion.String("function", "MessagePassing.handleSubmitVote"))
		// Get the ForListner (which should be initialized)
		if listenerNode == nil {
			voteSpan.RecordError(fmt.Errorf("ForListner not initialized"))
			voteSpan.SetAttributes(attribute.String("status", "listener_not_initialized"))
			duration := time.Since(startTime).Seconds()
			voteSpan.SetAttributes(attribute.Float64("duration", duration))
			logger().Error(voteSpanCtx, "ForListner not initialized - cannot process vote",
				fmt.Errorf("ForListner not initialized"),
				ion.String("remote_peer_id", remotePeer.String()),
				ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
				ion.String("log_file", LOG_FILE),
				ion.String("topic", TOPIC),
				ion.String("function", "MessagePassing.handleSubmitVote"))
			return
		}

		// Create GossipPubSub for this node
		gps := AVCStruct.NewGossipPubSubBuilder(nil).
			SetHost(listenerNode.Host).
			SetProtocol(config.BuddyNodesMessageProtocol).
			Build()

		// Create and set PubSub_BuddyNode
		pubSubBuddyNode := NewBuddyNode(voteSpanCtx, listenerNode.Host, &listenerNode.BuddyNodes, nil, gps)
		AVCStruct.NewGlobalVariables().Set_PubSubNode(pubSubBuddyNode)
		pubSubNode = pubSubBuddyNode
		logger().Info(voteSpanCtx, "PubSub_BuddyNode initialized successfully", //hotpath:ok once per process (first vote only)
			ion.String("remote_peer_id", remotePeer.String()),
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("log_file", LOG_FILE),
			ion.String("topic", TOPIC),
			ion.String("function", "MessagePassing.handleSubmitVote"))
	}

	if listenerNode == nil {
		voteSpan.RecordError(fmt.Errorf("ForListner not initialized"))
		voteSpan.SetAttributes(attribute.String("status", "listener_not_initialized"))
		duration := time.Since(startTime).Seconds()
		voteSpan.SetAttributes(attribute.Float64("duration", duration))
		logger().Error(voteSpanCtx, "ForListner not initialized - cannot process vote",
			fmt.Errorf("ForListner not initialized"),
			ion.String("remote_peer_id", remotePeer.String()),
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("log_file", LOG_FILE),
			ion.String("topic", TOPIC),
			ion.String("function", "MessagePassing.handleSubmitVote"))
		return
	}

	// Add vote to local CRDT Engine WITHOUT republishing to pubsub (to avoid loops)
	// Parse the vote message
	var voteData map[string]interface{}
	if err := json.Unmarshal([]byte(message.Message), &voteData); err != nil {
		voteSpan.RecordError(err)
		voteSpan.SetAttributes(attribute.String("status", "unmarshal_failed"))
		duration := time.Since(startTime).Seconds()
		voteSpan.SetAttributes(attribute.Float64("duration", duration))
		logger().Error(voteSpanCtx, "Failed to unmarshal vote message",
			err,
			ion.String("remote_peer_id", remotePeer.String()),
			ion.String("message", message.Message),
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("log_file", LOG_FILE),
			ion.String("topic", TOPIC),
			ion.String("function", "MessagePassing.handleSubmitVote"))
		return
	}

	// Validate sender authenticity
	if message.Sender != s.Conn().RemotePeer() {
		voteSpan.RecordError(fmt.Errorf("sender mismatch"))
		voteSpan.SetAttributes(attribute.String("status", "sender_mismatch"))
		duration := time.Since(startTime).Seconds()
		voteSpan.SetAttributes(attribute.Float64("duration", duration))
		logger().Error(voteSpanCtx, "Sender mismatch - dropping vote",
			fmt.Errorf("sender mismatch: declared %s, connection %s", message.Sender, s.Conn().RemotePeer()),
			ion.String("declared_sender", message.Sender.String()),
			ion.String("connection_peer", s.Conn().RemotePeer().String()),
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("log_file", LOG_FILE),
			ion.String("topic", TOPIC),
			ion.String("function", "MessagePassing.handleSubmitVote"))
		return
	}

	// Validate vote payload fields
	voteValueRaw, hasVote := voteData["vote"]
	blockHashRaw, hasBlockHash := voteData["block_hash"]
	if !hasVote || !hasBlockHash {
		voteSpan.RecordError(fmt.Errorf("missing vote or block_hash"))
		voteSpan.SetAttributes(attribute.String("status", "invalid_payload"))
		duration := time.Since(startTime).Seconds()
		voteSpan.SetAttributes(attribute.Float64("duration", duration))
		logger().Error(voteSpanCtx, "Missing vote or block_hash in payload - dropping vote",
			fmt.Errorf("missing vote or block_hash"),
			ion.String("remote_peer_id", remotePeer.String()),
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("log_file", LOG_FILE),
			ion.String("topic", TOPIC),
			ion.String("function", "MessagePassing.handleSubmitVote"))
		return
	}
	voteValue, ok := voteValueRaw.(float64)
	if !ok || (voteValue != 1 && voteValue != -1) {
		voteSpan.RecordError(fmt.Errorf("invalid vote value"))
		voteSpan.SetAttributes(attribute.String("status", "invalid_vote_value"))
		duration := time.Since(startTime).Seconds()
		voteSpan.SetAttributes(attribute.Float64("duration", duration))
		logger().Error(voteSpanCtx, "Invalid vote value - dropping vote",
			fmt.Errorf("invalid vote value: %v", voteValueRaw),
			ion.String("remote_peer_id", remotePeer.String()),
			ion.String("vote_value", fmt.Sprintf("%v", voteValueRaw)),
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("log_file", LOG_FILE),
			ion.String("topic", TOPIC),
			ion.String("function", "MessagePassing.handleSubmitVote"))
		return
	}
	blockHash, ok := blockHashRaw.(string)
	if !ok || blockHash == "" {
		voteSpan.RecordError(fmt.Errorf("invalid block_hash"))
		voteSpan.SetAttributes(attribute.String("status", "invalid_block_hash"))
		duration := time.Since(startTime).Seconds()
		voteSpan.SetAttributes(attribute.Float64("duration", duration))
		logger().Error(voteSpanCtx, "Invalid block_hash - dropping vote",
			fmt.Errorf("invalid block_hash: %v", blockHashRaw),
			ion.String("remote_peer_id", remotePeer.String()),
			ion.String("block_hash", fmt.Sprintf("%v", blockHashRaw)),
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("log_file", LOG_FILE),
			ion.String("topic", TOPIC),
			ion.String("function", "MessagePassing.handleSubmitVote"))
		return
	}

	// Explorer lifecycle: count this authenticated, valid vote toward the block's
	// live "N nodes voted" tally. Distinct voters only (deduped by peer inside the
	// registry); no-op unless this node proposed the block. Best-effort, guarded.
	lifecycle.IncVoteArrival(blockHash, remotePeer.String(), voteValue > 0)

	voteSpan.SetAttributes(
		attribute.Float64("vote_value", voteValue),
		attribute.String("block_hash", blockHash),
	)

	if _, exists := voteData["vote"]; exists {
		// "Count every validator's vote in the buddy tally again" LLD, C4:
		// ingest into the v2, block-keyed vote CRDT — the only keyspace the
		// tally reads. This used to be ordered deliberately ahead of a
		// legacy write below it, so that write's own early-return failure
		// path could never cost a vote the tally would otherwise have
		// counted — that legacy write was removed outright (W2, legacy-CRDT
		// migration Phase 3), so there is nothing left to be ordered ahead
		// of; this call is now simply the ingest. Non-fatal: an unsigned or
		// malformed vote (e.g. from a validator with no BLS key material, or
		// a pre-upgrade peer) is simply not counted, logged, not an error.
		if err := Structs.IngestValidatorVote(listenerNode.VoteCRDTLayer, remotePeer, message.Message, "direct"); err != nil {
			logger().Warn(voteSpanCtx, "validator vote: v2 CRDT ingest failed (vote not counted by this buddy)",
				ion.Err(err),
				ion.String("remote_peer_id", remotePeer.String()),
				ion.String("block_hash", blockHash),
				ion.String("function", "MessagePassing.handleSubmitVote"))
		}

		// W2 (legacy-CRDT migration, Phase 3 — stop legacy writes): this used
		// to also write the remote peer's vote into the legacy CRDT, keyed on
		// message.Sender. Not deleted outright — see W1's comment in
		// Vote/Trigger.go for the full reasoning (voterPeerIDsForBlock's
		// rescue, since ported to v2, Phase 6 removal). The v2 ingest above
		// is independent and unaffected.

		// D-26(a) phase 2: the republish-to-pubsub relay that used to live here
		// is REMOVED.
		//
		// It existed because a vote arrived here over a direct stream addressed
		// to this one node, and the rest of the committee had no other way to
		// see it. It republished under THIS node's gossipsub identity while the
		// payload kept the original voter's, which is precisely why the vote
		// CRDT could not key on the authenticated sender: on every honest relay
		// the two legitimately disagreed. A guard comparing them was tried
		// (617dd0e) and reverted for exactly that reason.
		//
		// Phase 1 removed the NEED for it: every voter now publishes
		// its own vote to PubSub_ConsensusChannel under its own authenticated
		// identity, in addition to the direct-stream send. With that in place
		// the relay only produced a duplicate — inert for the tally, since the
		// vote CRDT dedupes an identical re-delivery (avc
		// TestAddVote_IdenticalRedeliveryIsIdempotent, v0.1.0-v3base.5: the
		// element string is deterministic and LWWSet.Adds is keyed on it), but
		// it cost one extra pubsub message per vote and, far more importantly,
		// it was the sole reason the ingest path had to trust a self-declared
		// sender field. Dropping it lets subscriptionService.go key the CRDT
		// write on msg.Sender, which closes D-26(a).
		//
		// PRECONDITION THIS SHIPPED ON — read before reverting phase 1: a node
		// that still only sends via direct stream has no republisher any more,
		// so its vote reaches exactly one peer and is invisible to everyone
		// else, with no error raised anywhere. This released as a coordinated
		// fleet-wide restart (operator-confirmed), riding the same restart the
		// v2 vote-CRDT read cutover already required. Do not re-introduce a
		// direct-stream-only vote path without restoring a relay with it.
	}

	duration := time.Since(startTime).Seconds()
	voteSpan.SetAttributes(attribute.Float64("duration", duration), attribute.String("status", "success"))
	logger().Debug(voteSpanCtx, "Successfully processed vote from peer",
		ion.String("remote_peer_id", remotePeer.String()),
		ion.Float64("duration", duration),
		ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
		ion.String("log_file", LOG_FILE),
		ion.String("topic", TOPIC),
		ion.String("function", "MessagePassing.handleSubmitVote"))

	// NOTE: Vote aggregation and BFT triggering is now handled separately
	// when BFT request is received from Sequencer
}

// RequestForVoteResult is now handled by handleVoteResultRequest
// This function was kept for backward compatibility but is deprecated

// handleAskForSubscription processes subscription request messages
//
//jmdn:hotpath
func (lh *ListenerHandler) handleAskForSubscription(logger_ctx context.Context, s network.Stream, message *AVCStruct.Message) {
	// Record trace span and close it
	subSpanCtx, subSpan := logger().Tracer("MessagePassing").Start(logger_ctx, "MessagePassing.handleAskForSubscription")
	defer subSpan.End()

	startTime := time.Now().UTC()
	remotePeer := s.Conn().RemotePeer()
	subSpan.SetAttributes(attribute.String("remote_peer_id", remotePeer.String()))

	// H5 (2026-10-22 audit): only the sequencer asks buddies to subscribe
	// (Sequencer/Communication.go). Any other peer could otherwise stack
	// subscriptions to the consensus channel.
	if ok, _ := sequencerid.AuthorizeSender(remotePeer.String(), true); !ok {
		subSpan.SetAttributes(attribute.String("status", "sender_not_sequencer"))
		logger().Warn(subSpanCtx, "Dropping subscription request not sent by the sequencer",
			ion.String("remote_peer_id", remotePeer.String()),
			ion.String("function", "MessagePassing.handleAskForSubscription"))
		return
	}

	logger().Info(subSpanCtx, "Received subscription request from peer", //hotpath:ok once per round
		ion.String("remote_peer_id", remotePeer.String()),
		ion.String("message", message.Message),
		ion.String("ack_stage", message.GetACK().GetStage()),
		ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
		ion.String("log_file", LOG_FILE),
		ion.String("topic", TOPIC),
		ion.String("function", "MessagePassing.handleAskForSubscription"))

	// Check if ForListner is initialized
	listenerNode := AVCStruct.NewGlobalVariables().Get_ForListner()
	if listenerNode == nil || listenerNode.Host == nil {
		subSpan.RecordError(fmt.Errorf("ForListner not initialized"))
		subSpan.SetAttributes(attribute.String("status", "listener_not_initialized"))
		duration := time.Since(startTime).Seconds()
		subSpan.SetAttributes(attribute.Float64("duration", duration))
		logger().Error(subSpanCtx, "ForListner not initialized - sending rejection response",
			fmt.Errorf("ForListner not initialized"),
			ion.String("remote_peer_id", remotePeer.String()),
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("log_file", LOG_FILE),
			ion.String("topic", TOPIC),
			ion.String("function", "MessagePassing.handleAskForSubscription"))
		lh.sendSubscriptionResponse(subSpanCtx, s, false)
		return
	}

	logger().Debug(subSpanCtx, "ForListner is initialized - processing subscription request",
		ion.String("remote_peer_id", remotePeer.String()),
		ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
		ion.String("log_file", LOG_FILE),
		ion.String("topic", TOPIC),
		ion.String("function", "MessagePassing.handleAskForSubscription"))

	// Use config.PubSub_ConsensusChannel as the GossipSub topic
	topicToSubscribe := config.PubSub_ConsensusChannel
	subSpan.SetAttributes(attribute.String("topic_to_subscribe", topicToSubscribe))

	logger().Debug(subSpanCtx, "Subscribing to GossipSub topic",
		ion.String("topic", topicToSubscribe),
		ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
		ion.String("log_file", LOG_FILE),
		ion.String("topic", TOPIC),
		ion.String("function", "MessagePassing.handleAskForSubscription"))

	// CRITICAL FIX: Reuse existing GossipNode/PubSub if available
	// Creating a new GossipPubSub for every request creates a new subscription to libp2p
	// without cancelling the old one, leading to a resource leak (thousands of goroutines).
	var gps *AVCStruct.GossipPubSub
	pubSubNode := AVCStruct.NewGlobalVariables().Get_PubSubNode()

	if pubSubNode != nil && pubSubNode.PubSub != nil {
		logger().Debug(subSpanCtx, "Reusing existing GossipPubSub instance",
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("log_file", LOG_FILE),
			ion.String("topic", TOPIC),
			ion.String("function", "MessagePassing.handleAskForSubscription"))
		gps = pubSubNode.PubSub
	} else {
		logger().Info(subSpanCtx, "Creating NEW GossipPubSub instance (First time initialization)", //hotpath:ok once per process (first request only)
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("log_file", LOG_FILE),
			ion.String("topic", TOPIC),
			ion.String("function", "MessagePassing.handleAskForSubscription"))
		// Create GossipPubSub using Pubsub_Builder.go
		gps = AVCStruct.NewGossipPubSubBuilder(nil).
			SetHost(listenerNode.Host).
			SetProtocol(config.BuddyNodesMessageProtocol).
			Build()

		// Create default Buddies instance
		defaultBuddies := AVCStruct.NewBuddiesBuilder(nil)
		buddy := NewBuddyNode(subSpanCtx, listenerNode.Host, defaultBuddies, nil, gps)
		AVCStruct.NewGlobalVariables().Set_PubSubNode(buddy)
	}

	// Delegate subscription logic to SubscriptionService with config.PubSub_ConsensusChannel
	service := Service.NewSubscriptionService(gps)

	err := service.HandleStreamSubscriptionRequest(subSpanCtx, topicToSubscribe)

	if err != nil {
		subSpan.RecordError(err)
		subSpan.SetAttributes(attribute.String("status", "subscription_failed"))
		duration := time.Since(startTime).Seconds()
		subSpan.SetAttributes(attribute.Float64("duration", duration))
		logger().Error(subSpanCtx, "Failed to subscribe to consensus channel via SubscriptionService",
			err,
			ion.String("remote_peer_id", remotePeer.String()),
			ion.String("topic", topicToSubscribe),
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("log_file", LOG_FILE),
			ion.String("topic", TOPIC),
			ion.String("function", "MessagePassing.handleAskForSubscription"))
		lh.sendSubscriptionResponse(subSpanCtx, s, false)
		return
	}

	logger().Info(subSpanCtx, "Successfully subscribed to consensus channel via SubscriptionService", //hotpath:ok once per round
		ion.String("remote_peer_id", remotePeer.String()),
		ion.String("topic", topicToSubscribe),
		ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
		ion.String("log_file", LOG_FILE),
		ion.String("topic", TOPIC),
		ion.String("function", "MessagePassing.handleAskForSubscription"))

	// IMPORTANT: sendSubscriptionResponse will close the stream
	// Make sure we send the response before the stream is closed
	lh.sendSubscriptionResponse(subSpanCtx, s, true)

	duration := time.Since(startTime).Seconds()
	subSpan.SetAttributes(attribute.Float64("duration", duration), attribute.String("status", "success"))
}

// handleSubscriptionResponse processes subscription response messages
func (lh *ListenerHandler) handleSubscriptionResponse(logger_ctx context.Context, s network.Stream, message *AVCStruct.Message) {
	// Record trace span and close it
	responseSpanCtx, responseSpan := logger().Tracer("MessagePassing").Start(logger_ctx, "MessagePassing.handleSubscriptionResponse")
	defer responseSpan.End()

	startTime := time.Now().UTC()
	remotePeer := s.Conn().RemotePeer()
	responseSpan.SetAttributes(attribute.String("remote_peer_id", remotePeer.String()))

	logger().Info(responseSpanCtx, "Received subscription response from peer",
		ion.String("remote_peer_id", remotePeer.String()),
		ion.String("message", message.Message),
		ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
		ion.String("log_file", LOG_FILE),
		ion.String("topic", TOPIC),
		ion.String("function", "MessagePassing.handleSubscriptionResponse"))

	accepted := message.GetACK().GetStatus() == "ACK_TRUE"
	responseSpan.SetAttributes(attribute.Bool("accepted", accepted))

	logger().Info(responseSpanCtx, "Subscription response from peer",
		ion.String("remote_peer_id", remotePeer.String()),
		ion.Bool("accepted", accepted),
		ion.String("status", map[bool]string{true: "ACCEPTED", false: "REJECTED"}[accepted]),
		ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
		ion.String("log_file", LOG_FILE),
		ion.String("topic", TOPIC),
		ion.String("function", "MessagePassing.handleSubscriptionResponse"))

	// Route the response to the ResponseHandler if available
	if lh.responseHandler != nil {
		lh.responseHandler.HandleResponse(s.Conn().RemotePeer(), accepted, "main")
		responseSpan.SetAttributes(attribute.String("response_handler", "routed"))
		logger().Info(responseSpanCtx, "Successfully routed subscription response to ResponseHandler",
			ion.String("remote_peer_id", remotePeer.String()),
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("log_file", LOG_FILE),
			ion.String("topic", TOPIC),
			ion.String("function", "MessagePassing.handleSubscriptionResponse"))
	} else {
		responseSpan.SetAttributes(attribute.String("response_handler", "none"))
		logger().Info(responseSpanCtx, "No ResponseHandler set - subscription response logged only",
			ion.String("remote_peer_id", remotePeer.String()),
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("log_file", LOG_FILE),
			ion.String("topic", TOPIC),
			ion.String("function", "MessagePassing.handleSubscriptionResponse"))
	}

	duration := time.Since(startTime).Seconds()
	responseSpan.SetAttributes(attribute.Float64("duration", duration), attribute.String("status", "success"))
}

// sendSubscriptionResponse sends ACK response for subscription requests
func (lh *ListenerHandler) sendSubscriptionResponse(logger_ctx context.Context, s network.Stream, accepted bool) {
	// Record trace span and close it
	sendSpanCtx, sendSpan := logger().Tracer("MessagePassing").Start(logger_ctx, "MessagePassing.sendSubscriptionResponse")
	defer sendSpan.End()

	startTime := time.Now().UTC()
	remotePeer := s.Conn().RemotePeer()
	sendSpan.SetAttributes(
		attribute.String("remote_peer_id", remotePeer.String()),
		attribute.Bool("accepted", accepted),
	)

	logger().Info(sendSpanCtx, "Sending subscription response",
		ion.String("remote_peer_id", remotePeer.String()),
		ion.Bool("accepted", accepted),
		ion.String("status", map[bool]string{true: "ACCEPTED", false: "REJECTED"}[accepted]),
		ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
		ion.String("log_file", LOG_FILE),
		ion.String("topic", TOPIC),
		ion.String("function", "MessagePassing.sendSubscriptionResponse"))

	host := s.Conn().LocalPeer()
	var ackBuilder *AVCStruct.ACK
	if accepted {
		ackBuilder = AVCStruct.NewACKBuilder().True_ACK_Message(host, config.Type_SubscriptionResponse)
	} else {
		ackBuilder = AVCStruct.NewACKBuilder().False_ACK_Message(host, config.Type_SubscriptionResponse)
	}

	message := AVCStruct.NewMessageBuilder(nil).
		SetSender(host).
		SetMessage(fmt.Sprintf("Subscription %s", map[bool]string{true: "accepted", false: "rejected"}[accepted])).
		SetTimestamp(time.Now().UTC().Unix()).
		SetACK(ackBuilder)

	messageBytes, err := json.Marshal(message)
	if err != nil {
		sendSpan.RecordError(err)
		sendSpan.SetAttributes(attribute.String("status", "marshal_failed"))
		duration := time.Since(startTime).Seconds()
		sendSpan.SetAttributes(attribute.Float64("duration", duration))
		logger().Error(sendSpanCtx, "Failed to marshal response",
			err,
			ion.String("remote_peer_id", remotePeer.String()),
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("log_file", LOG_FILE),
			ion.String("topic", TOPIC),
			ion.String("function", "MessagePassing.sendSubscriptionResponse"))
		s.Close()
		return
	}

	// Send response back through the SAME stream (SubmitMessageProtocol)
	bytesWritten, err := s.Write([]byte(string(messageBytes) + string(rune(config.Delimiter))))
	if err != nil {
		sendSpan.RecordError(err)
		sendSpan.SetAttributes(attribute.String("status", "write_failed"), attribute.Int("bytes_written", bytesWritten))
		duration := time.Since(startTime).Seconds()
		sendSpan.SetAttributes(attribute.Float64("duration", duration))
		logger().Error(sendSpanCtx, "Failed to write response",
			err,
			ion.Int("bytes_written", bytesWritten),
			ion.String("remote_peer_id", remotePeer.String()),
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("log_file", LOG_FILE),
			ion.String("topic", TOPIC),
			ion.String("function", "MessagePassing.sendSubscriptionResponse"))
		s.Close()
		return
	}

	// Use CloseWrite to signal we're done writing but allow the sender to finish reading
	// This prevents "stream reset (remote)" errors caused by closing while sender is still reading
	if closeWriter, ok := s.(interface{ CloseWrite() error }); ok {
		if err := closeWriter.CloseWrite(); err != nil {
			// If CloseWrite fails, log and close the whole stream
			logger().Warn(sendSpanCtx, "CloseWrite failed, closing stream directly",
				ion.String("error", err.Error()),
				ion.String("remote_peer_id", remotePeer.String()),
				ion.String("function", "MessagePassing.sendSubscriptionResponse"))
			s.Close()
			return
		}
	}

	// Give more time for the response to be received before full close
	// 200ms accounts for network latency and sender processing time
	// This is critical for preventing stream reset errors after prolonged runtime
	time.Sleep(200 * time.Millisecond)

	s.Close()

	duration := time.Since(startTime).Seconds()
	sendSpan.SetAttributes(attribute.Float64("duration", duration), attribute.Int("bytes_written", bytesWritten), attribute.String("status", "success"))
	logger().Info(sendSpanCtx, "Successfully sent subscription response",
		ion.String("remote_peer_id", remotePeer.String()),
		ion.Bool("accepted", accepted),
		ion.Int("bytes_written", bytesWritten),
		ion.Float64("duration", duration),
		ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
		ion.String("log_file", LOG_FILE),
		ion.String("topic", TOPIC),
		ion.String("function", "MessagePassing.sendSubscriptionResponse"))
}

// handleVoteResultRequest handles request for vote aggregation result from a buddy node
func (lh *ListenerHandler) handleVoteResultRequest(logger_ctx context.Context, s network.Stream, message *AVCStruct.Message) {
	// Record trace span and close it
	voteResultSpanCtx, voteResultSpan := logger().Tracer("MessagePassing").Start(logger_ctx, "MessagePassing.handleVoteResultRequest")
	defer voteResultSpan.End()

	startTime := time.Now().UTC()
	remotePeer := s.Conn().RemotePeer()
	voteResultSpan.SetAttributes(attribute.String("remote_peer_id", remotePeer.String()))

	logger().Info(voteResultSpanCtx, "Received vote result request from Sequencer",
		ion.String("remote_peer_id", remotePeer.String()),
		ion.String("message", message.Message),
		ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
		ion.String("log_file", LOG_FILE),
		ion.String("topic", TOPIC),
		ion.String("function", "MessagePassing.handleVoteResultRequest"))

	// Retry up to 3 times in case the global listener node is not yet set
	// (race between node init and the sequencer's first pull request).
	// G5 (legacy-CRDT gate cleanup): this used to also wait for
	// listenerNode.CRDTLayer != nil, gating the entire vote-result response —
	// sync, the diagnostic print, and the v2-only tally below — on the
	// LEGACY engine's readiness, even though none of those three need it.
	// listenerNode itself is the only real precondition here.
	var listenerNode *AVCStruct.BuddyNode
	for i := 0; i < 3; i++ {
		listenerNode = AVCStruct.NewGlobalVariables().Get_ForListner()
		if listenerNode != nil {
			break
		}
		if i < 2 {
			time.Sleep(100 * time.Millisecond)
		}
	}
	if listenerNode == nil {
		voteResultSpan.RecordError(fmt.Errorf("listener node not initialized"))
		voteResultSpan.SetAttributes(attribute.String("status", "node_not_initialized"))
		duration := time.Since(startTime).Seconds()
		voteResultSpan.SetAttributes(attribute.Float64("duration", duration))
		logger().Error(voteResultSpanCtx, "Listener node not initialized",
			fmt.Errorf("listener node not initialized"),
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("log_file", LOG_FILE),
			ion.String("topic", TOPIC),
			ion.String("function", "MessagePassing.handleVoteResultRequest"))
		// Write a plain-text error response so the sequencer does not receive
		// bare EOF. We avoid the message builder here because peer.ID contains
		// raw multihash bytes that are not valid UTF-8 and will cause
		// json.Marshal to fail silently, resulting in a bare EOF anyway.
		writeRawError(s, `{"error":"listener node not initialized","vote_result":0}`, config.Delimiter)
		return
	}

	// Requester auth: the vote-result request asks this node to BLS-sign an
	// aggregated vote. Only the authenticated sequencer — always a member of this
	// node's authenticated buddy set — may request it. Reject every other peer so
	// no peer can obtain a genuine committee signature for a caller-supplied hash.
	// The stream's remote peer ID is transport-authenticated, so this membership
	// check is sound. Fail closed: an unknown buddy set authorizes no one.
	// D-26(d) (AVC-CONSENSUS-HANDOVER.md rev 7): the gate is now permanently
	// enforced (no more default-off / observe-only shadow rung — that rung's
	// entire purpose was answering whether it was safe to flip the flag, and
	// it now IS flipped, unconditionally, as part of this coordinated
	// release; see consensus_vote_authz.go).
	if !voteRequesterAuthorized(remotePeer) {
		voteResultSpan.SetAttributes(attribute.String("status", "unauthorized_vote_requester"))
		logger().Warn(voteResultSpanCtx, "Rejecting vote result request: requester is not an authorized committee member",
			ion.String("remote_peer_id", remotePeer.String()),
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("function", "MessagePassing.handleVoteResultRequest"))
		ackMessage := AVCStruct.NewACKBuilder().False_ACK_Message(listenerNode.PeerID, config.Type_VoteResult)
		response := AVCStruct.NewMessageBuilder(nil).
			SetSender(listenerNode.PeerID).
			SetMessage(`{"error":"unauthorized: vote result requests are accepted only from the committee sequencer"}`).
			SetTimestamp(time.Now().UTC().Unix()).
			SetACK(ackMessage)
		responseBytes, _ := json.Marshal(response)
		_, _ = s.Write([]byte(string(responseBytes) + string(rune(config.Delimiter))))
		return
	}

	// Vote sync-gate: an unsynced node MUST NOT participate in consensus. A node
	// with no local chain, or one still catching up, has not authenticated the
	// block it would vote on — so it abstains instead of signing a vote over
	// unverified state. Wired at startup (SetConsensusSyncGate); when unset the
	// node is permitted (sequencer / tests).
	if !consensusVoteReady() {
		voteResultSpan.SetAttributes(attribute.String("status", "abstain_not_synced"))
		logger().Warn(voteResultSpanCtx, "Abstaining from consensus vote: node not synced",
			ion.String("remote_peer_id", remotePeer.String()),
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("function", "MessagePassing.handleVoteResultRequest"))
		ackMessage := AVCStruct.NewACKBuilder().False_ACK_Message(listenerNode.PeerID, config.Type_VoteResult)
		response := AVCStruct.NewMessageBuilder(nil).
			SetSender(listenerNode.PeerID).
			SetMessage(`{"error":"node not synced; abstaining from consensus"}`).
			SetTimestamp(time.Now().UTC().Unix()).
			SetACK(ackMessage)
		responseBytes, _ := json.Marshal(response)
		_, _ = s.Write([]byte(string(responseBytes) + string(rune(config.Delimiter))))
		return
	}

	// Parse optional request payload (block hash scoping + block height)
	var targetBlockHash string
	var targetBlockNumber uint64
	var targetConsensusHash string
	// targetPeriod is the round (Period) of the LOCALLY known block, used by
	// the per-round signing lock below (fix 3, internal/roundlock).
	var targetPeriod uint64
	var voteResultReq struct {
		BlockHash     string `json:"block_hash"`
		BlockNumber   uint64 `json:"block_number"`   // bind the vote to this height (v3). JSON number — sequencer emits it as a number.
		ConsensusHash string `json:"consensus_hash"` // bind the vote to the consensus-fields digest too (v4). Empty => v3.
		// Committee locking rule (locking_phases.go): phase, and the
		// certificates a phase carries.
		lockingRequest
	}
	// functions which retuning the response should return the same format
	if err := json.Unmarshal([]byte(message.Message), &voteResultReq); err == nil {
		targetBlockHash = voteResultReq.BlockHash
		targetBlockNumber = voteResultReq.BlockNumber
		targetConsensusHash = voteResultReq.ConsensusHash
		if targetBlockHash != "" {
			logger().Info(context.Background(), "🎯 Target block hash from request: %s")
		}
		// COMMIT and TIMEOUT need no local block and no tally: the prepare or
		// timeout certificate they carry is the evidence (locking_phases.go).
		// BODY returns this node's copy of a proposal it received.
		switch voteResultReq.Phase {
		case PhaseCommit:
			handleLockingCommit(s, listenerNode, voteResultReq.lockingRequest)
			return
		case PhaseTimeout:
			handleLockingTimeout(s, listenerNode, voteResultReq.BlockNumber, voteResultReq.lockingRequest)
			return
		case PhaseBody:
			handleLockingBody(s, listenerNode, voteResultReq.BlockHash)
			return
		case "", PhasePrepare:
		default:
			err := refusedFor(metrics.RefusalBadRequest, fmt.Errorf("unknown phase %q", voteResultReq.Phase))
			countEarlyRefusal(voteResultReq.Phase, err)
			writeLockingRefusal(s, voteResultReq.Phase, err)
			return
		}
	} else {
		log.Warn().
			Str("remote_peer_id", remotePeer.String()).
			Err(err).
			Msg("vote result request: payload not valid JSON or missing block_hash; rejecting")
		// If no valid JSON payload, reject to avoid mixing blocks
		ackMessage := AVCStruct.NewACKBuilder().False_ACK_Message(listenerNode.PeerID, config.Type_VoteResult)
		response := AVCStruct.NewMessageBuilder(nil).
			SetSender(listenerNode.PeerID).
			SetMessage(fmt.Sprintf(`{"error":"invalid vote result request: %v"}`, err)).
			SetTimestamp(time.Now().UTC().Unix()).
			SetACK(ackMessage)
		responseBytes, _ := json.Marshal(response)
		_, _ = s.Write([]byte(string(responseBytes) + string(rune(config.Delimiter))))
		logger().Info(context.Background(), "❌ Invalid vote result request payload; rejecting")
		return
	}

	// D-26(c): resolve the BLOCK IDENTITY LOCALLY. The caller may say WHICH
	// block; it must not say what that block's height or consensus digest IS.
	//
	// THE DEFECT. Everything above parsed block_hash, block_number and
	// consensus_hash out of the requester's payload and passed all three
	// straight to SignMessageForBlock — this node never looked the block up.
	// Combined with the requester gate being default-off and its authoritative
	// source unwired (D-26d, consensus_vote_authz.go:20/:136), any peer that
	// could open a SubmitMessageProtocol stream could obtain a genuine committee
	// BLS signature over a (hash, height, digest) triple of its own choosing.
	// The signature is real; only the thing it attests to was attacker-supplied.
	//
	// THE FIX. Look the block up in this node's own consensus cache and sign
	// ITS height and ITS consensus digest. The request's block_hash still
	// selects the block — that part is legitimately the caller's to choose, and
	// the tally below is scoped by it — but block_number and consensus_hash are
	// now this node's own view, so a mismatched pair cannot be signed into
	// existence.
	//
	// REFUSING WHEN THE BLOCK IS UNKNOWN IS SAFE, not merely strict. Two
	// independent reasons: (1) the cache is keyed on ZKBlock.BlockHash and is
	// never evicted in production — RemoveGloalVarCacheConsensusMessage and
	// ClearGloalVarCacheConsensusMessage have no non-test callers — so "absent"
	// means this node genuinely never saw the block, not that it aged out;
	// (2) ProcessVotesFromCRDT below is already scoped by targetBlockHash and
	// errors out (after 3 retries) when no votes exist for it, and that error
	// path already returns without signing. So an invented hash was already
	// failing a few lines later; this makes it fail here, for the right reason,
	// and additionally covers the case where votes exist for a block this node
	// itself never received.
	//
	// Scoped to the block-bound path. An empty block_hash still takes the legacy
	// unbound SignMessage branch untouched, and a local block carrying no
	// ConsensusHash yields "" -> a v3 signature, which is the documented
	// fallback the verify sites already handle.
	if targetBlockHash != "" {
		localCM := AVCStruct.LookupConsensusMessageByBlockHash(targetBlockHash)
		if localCM == nil || localCM.ZKBlock == nil {
			voteResultSpan.SetAttributes(attribute.String("status", "unknown_block_refused"))
			logger().Warn(voteResultSpanCtx, "Refusing to sign a vote for a block this node has never seen (D-26c)",
				ion.String("remote_peer_id", remotePeer.String()),
				ion.String("requested_block_hash", targetBlockHash),
				ion.Uint64("requested_block_number", targetBlockNumber),
				ion.String("function", "MessagePassing.handleVoteResultRequest"))
			writeRawError(s, `{"error":"unknown block: this node has no consensus message for the requested block hash","vote_result":0}`, config.Delimiter)
			return
		}

		// ConsensusHashHex is the codebase's own idiom for this (config/ZKBlock.go):
		// "" on a zero hash, which selects the v3 vote domain rather than binding an
		// all-zero digest. Using it keeps this call site consistent with every other
		// vote sign/verify site and avoids a second way to spell the same check.
		localNumber := localCM.ZKBlock.BlockNumber
		localConsensusHash := localCM.ZKBlock.ConsensusHashHex()

		// Disagreement is not rejected — this node signs its own view either way,
		// so there is nothing left to exploit — but it is never silent. A
		// mismatch means either a buggy/rolling sequencer or an attempt to steer
		// what gets signed, and both need to be visible.
		if targetBlockNumber != localNumber || (targetConsensusHash != "" && targetConsensusHash != localConsensusHash) {
			logger().Warn(voteResultSpanCtx, "Vote-result request disagrees with this node's own view of the block — signing the LOCAL values (D-26c)",
				ion.String("remote_peer_id", remotePeer.String()),
				ion.String("block_hash", targetBlockHash),
				ion.Uint64("requested_block_number", targetBlockNumber),
				ion.Uint64("local_block_number", localNumber),
				ion.String("requested_consensus_hash", targetConsensusHash),
				ion.String("local_consensus_hash", localConsensusHash),
				ion.String("function", "MessagePassing.handleVoteResultRequest"))
		}

		targetBlockNumber = localNumber
		targetConsensusHash = localConsensusHash
		targetPeriod = localCM.ZKBlock.Period
	}

	// The two rules never mix at one height: from consensus.locking_from_height
	// on only a PREPARE is signed here, below it never.
	if locked := targetBlockHash != "" && lockingActiveAt(targetBlockNumber); locked != (voteResultReq.Phase == PhasePrepare) {
		err := refusedFor(metrics.RefusalWrongRule, fmt.Errorf("height %d: the locking rule is active=%v, request phase %q", targetBlockNumber, locked, voteResultReq.Phase))
		countEarlyRefusal(voteResultReq.Phase, err)
		logger().Warn(voteResultSpanCtx, "Refusing a vote-result request under the wrong rule for its height",
			ion.Uint64("block_number", targetBlockNumber),
			ion.String("phase", voteResultReq.Phase),
			ion.String("remote_peer_id", remotePeer.String()),
			ion.String("function", "MessagePassing.handleVoteResultRequest"))
		writeLockingRefusal(s, voteResultReq.Phase, err)
		return
	}
	if voteResultReq.Phase == PhasePrepare {
		if err := lockingRequesterOK(remotePeer); err != nil {
			countEarlyRefusal(PhasePrepare, err)
			writeLockingRefusal(s, PhasePrepare, err)
			return
		}
	}

	// Ensure buddy nodes are populated from the cached consensus message
	// This guards cases where the broadcast handler didn't run yet on this node
	if len(listenerNode.BuddyNodes.Buddies_Nodes) == 0 {
		logger().Info(context.Background(), "⚠️ Buddy list empty at vote result request; attempting to populate from consensus cache")
		buddyIDs := make([]peer.ID, 0, roundCommitteeSizeFor(targetBlockHash))
		count := 0
		for _, consensusMsg := range AVCStruct.SnapshotConsensusMessages() {
			if consensusMsg == nil || consensusMsg.Buddies == nil {
				continue
			}
			for i := 0; i < roundCommitteeSizeFor(targetBlockHash) && i < len(consensusMsg.Buddies); i++ {
				if b, ok := consensusMsg.Buddies[i]; ok {
					if b.PeerID != listenerNode.PeerID {
						buddyIDs = append(buddyIDs, b.PeerID)
						count++
						if count >= roundCommitteeSizeFor(targetBlockHash) {
							break
						}
					}
				}
			}
			if count >= roundCommitteeSizeFor(targetBlockHash) {
				break
			}
		}
		if len(buddyIDs) > 0 {
			listenerNode.BuddyNodes.Buddies_Nodes = buddyIDs
			logger().Info(context.Background(), fmt.Sprintf("✅ Populated buddy nodes from cache: %d peers (MaxMainPeers=%d)", len(buddyIDs), config.MaxMainPeers))
		} else {
			logger().Info(context.Background(), "⚠️ Could not populate buddy nodes from cache")
		}
	}
	log.Info().
		Str("remote_peer_id", remotePeer.String()).
		Int("buddy_count", len(listenerNode.BuddyNodes.Buddies_Nodes)).
		Msg("vote result request: buddy nodes populated")

	// 🔄 CRDT SYNC: Sync CRDT data before processing votes.
	// remote_peer_id + target_block_hash are logged on every line in this
	// step so a single request's start/outcome can be grepped together out
	// of a busy console — see also the "committee:"-prefixed lines added for
	// the same reason in messaging/committee_v2.go.
	crdtSyncStart := time.Now().UTC()
	log.Info().
		Str("remote_peer_id", remotePeer.String()).
		Str("target_block_hash", targetBlockHash).
		Msg("vote result request: triggering CRDT sync before processing votes")
	if err := TriggerCRDTSyncForBuddyNode(logger_ctx, listenerNode, targetBlockHash, targetBlockNumber); err != nil {
		log.Warn().
			Str("remote_peer_id", remotePeer.String()).
			Str("target_block_hash", targetBlockHash).
			Dur("elapsed", time.Since(crdtSyncStart)).
			Err(err).
			Msg("vote result request: CRDT sync failed; continuing with existing (possibly stale) CRDT data")
		// Don't fail the vote processing, just log the warning
	} else {
		log.Info().
			Str("remote_peer_id", remotePeer.String()).
			Str("target_block_hash", targetBlockHash).
			Dur("elapsed", time.Since(crdtSyncStart)).
			Msg("vote result request: CRDT sync completed successfully")
	}

	// Process votes from CRDT — retry up to 3 times with 300ms waits.
	// The sequencer may query the buddy immediately after it sent its vote,
	// before the vote has been replicated into the buddy's CRDT via pubsub.
	var result int8
	var rejectionReasons map[string]string
	var voteCertificate *Structs.VoteCertificate
	var validatorCertificate *avcvotes.VoteCertificate
	var err error
	const maxCRDTAttempts = 3
	for attempt := 1; attempt <= maxCRDTAttempts; attempt++ {
		result, rejectionReasons, voteCertificate, validatorCertificate, err = Structs.ProcessVotesFromCRDT(voteResultSpanCtx, listenerNode, targetBlockHash, targetBlockNumber)
		if err == nil {
			break
		}
		if attempt < maxCRDTAttempts {
			logger().Info(voteResultSpanCtx, "CRDT has no votes yet — waiting before retry",
				ion.Int("attempt", attempt),
				ion.Int("max_attempts", maxCRDTAttempts),
				ion.String("target_block_hash", targetBlockHash),
				ion.String("function", "MessagePassing.handleVoteResultRequest"))
			time.Sleep(300 * time.Millisecond)
		}
	}
	if err != nil {
		voteResultSpan.RecordError(err)
		voteResultSpan.SetAttributes(attribute.String("status", "process_votes_failed"))
		duration := time.Since(startTime).Seconds()
		voteResultSpan.SetAttributes(attribute.Float64("duration", duration))
		logger().Error(voteResultSpanCtx, "Failed to process votes from CRDT after retries",
			err,
			ion.String("target_block_hash", targetBlockHash),
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("log_file", LOG_FILE),
			ion.String("topic", TOPIC),
			ion.String("function", "MessagePassing.handleVoteResultRequest"))
		// Use raw write — avoids peer.ID UTF-8 marshaling failure.
		writeRawError(s, fmt.Sprintf(`{"error":"process votes failed","vote_result":0,"detail":%q}`, err.Error()), config.Delimiter)
		return
	}

	voteResultSpan.SetAttributes(
		attribute.Int("vote_result", int(result)),
		attribute.String("target_block_hash", targetBlockHash),
	)

	// Sign the vote BOUND to this block so it cannot be reused on another block.
	// Falls back to legacy unbound signing only when block-bound emission is
	// disabled or the block hash is unavailable.
	var blsResp BLS_Signer.BLSresponse
	var status bool
	// R1/R2 (internal/roundlock): sign at most one block per (height, period),
	// and never a lower period of a height than one already signed. A refusal
	// carries this node's highest signed period for the height, which a
	// sequencer that restarted mid-height uses to resume above every round it
	// already burned (messaging.ProposerPeriods).
	roundReservedHere := false
	if voteResultReq.Phase == PhasePrepare {
		// Locked height: the locking ledger, not roundlock, decides. Only an
		// approval is signed; a rejection goes back unsigned with its reasons.
		if result == 1 {
			blsResp, err = lockingPrepare(targetBlockNumber, targetPeriod, targetBlockHash, targetConsensusHash, voteResultReq.TC)
			if err != nil {
				// The ledger refused (locked elsewhere, timed out, no
				// justification). Answer as a dissent in the usual envelope,
				// unsigned, so the sequencer sees this member's answer and
				// its reason rather than no answer at all.
				logger().Warn(voteResultSpanCtx, "Refusing to PREPARE",
					ion.Uint64("block_number", targetBlockNumber),
					ion.Uint64("period", targetPeriod),
					ion.String("error", err.Error()),
					ion.String("function", "MessagePassing.handleVoteResultRequest"))
				result = -1
				blsResp = BLS_Signer.BLSresponse{}
				if rejectionReasons == nil {
					rejectionReasons = map[string]string{}
				}
				rejectionReasons[listenerNode.PeerID.String()] = "locking: " + err.Error()
				err = nil
			} else {
				status = true
			}
		}
	} else if targetBlockHash != "" {
		fresh, err := lockBlockResultRound(targetBlockNumber, targetPeriod, targetBlockHash, targetConsensusHash)
		if err != nil {
			var highest uint64
			var rr *roundRefusal
			if errors.As(err, &rr) {
				highest = rr.Highest
			}
			logger().Warn(voteResultSpanCtx, "Refusing to sign a block result for this round",
				ion.Uint64("block_number", targetBlockNumber),
				ion.Uint64("period", targetPeriod),
				ion.Uint64("highest_signed_period", highest),
				ion.String("error", err.Error()),
				ion.String("function", "MessagePassing.handleVoteResultRequest"))
			writeRawError(s, fmt.Sprintf(`{"error":%q,"vote_result":0,"highest_period":%d}`, err.Error(), highest), config.Delimiter)
			return
		}
		// F-9: only a reservation THIS call created may be released below. A
		// re-entry (a retried vote-result request) rides an earlier attempt
		// that may already have shipped a signature.
		roundReservedHere = fresh
	}
	if voteResultReq.Phase == PhasePrepare {
		// Signed (or deliberately left unsigned) above.
	} else if BLS_Signer.EmitBlockBoundVotes && targetBlockHash != "" {
		// targetConsensusHash was resolved from this node's own cached block
		// above (D-26c) and must be non-empty for any real (non-genesis) block
		// — checkConsensusBinding rejects a received block with no
		// ConsensusHash. SignMessageForBlock errors on an empty hash rather
		// than silently signing an unbound vote; err is checked below.
		blsResp, status, err = BLS_Signer.SignMessageForBlock(result, BLS_Signer.DomainChainID(), targetBlockNumber, targetBlockHash, targetConsensusHash)
	} else {
		blsResp, status, err = BLS_Signer.SignMessage(result)
	}
	if voteResultReq.Phase == PhasePrepare {
		// No roundlock reservation was taken, and an unsigned rejection is
		// the intended answer.
	} else if err != nil || !status {
		// F-3: lockBlockResultRound above already reserved this round on
		// INTENT, before this signing attempt ran. No valid signature was
		// actually produced, so release that reservation now - otherwise this
		// node could never sign a block for the round for the rest of this
		// process's life. See unlockBlockResultRound's doc comment
		// (round_lock.go).
		if roundReservedHere {
			unlockBlockResultRound(targetBlockNumber, targetPeriod, targetBlockHash, targetConsensusHash)
		}
		errMsg := "unknown error"
		if err != nil {
			errMsg = err.Error()
		}
		voteResultSpan.RecordError(err)
		voteResultSpan.SetAttributes(attribute.String("bls_signature_status", "failed"))
		logger().Warn(voteResultSpanCtx, "Failed to create BLS signature for BFT result",
			ion.String("error", errMsg),
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("log_file", LOG_FILE),
			ion.String("topic", TOPIC),
			ion.String("function", "MessagePassing.handleVoteResultRequest"))
	} else {
		voteResultSpan.SetAttributes(attribute.String("bls_signature_status", "success"))
		logger().Info(voteResultSpanCtx, "BLS signature created successfully",
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("log_file", LOG_FILE),
			ion.String("topic", TOPIC),
			ion.String("function", "MessagePassing.handleVoteResultRequest"))
	}
	// Attach local PeerID into BLS payload
	blsResp.SetPeerID(listenerNode.PeerID.String())

	logger().Info(voteResultSpanCtx, "Vote aggregation result",
		ion.Int("result", int(result)),
		ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
		ion.String("log_file", LOG_FILE),
		ion.String("topic", TOPIC),
		ion.String("function", "MessagePassing.handleVoteResultRequest"))

	// Send the result back
	resultData := map[string]interface{}{
		"result":            result,
		"bls":               blsResp,
		"rejection_reasons": rejectionReasons,
	}
	if voteResultReq.Phase != "" {
		resultData["phase"] = voteResultReq.Phase
	}
	// Phase 1.5 (VALIDATOR-SCALE-VOTE-AGGREGATION-LLD.md §12.5): carried as
	// additional evidence only — omitted entirely (not sent as null) when the
	// v2 path didn't produce one, e.g. flag off or zero YES voters. The
	// sequencer does not read this key yet; parseVoteResultResponse
	// unmarshals into map[string]interface{} and only looks up keys it
	// knows about, so adding it here is safe with zero sequencer-side change.
	if voteCertificate != nil {
		resultData["certificate"] = voteCertificate
	}
	// §5 (VALIDATOR-SCALE-VOTE-AGGREGATION-LLD.md): the bitmap-capable,
	// full-validator-scale certificate (§4/§6), under its own key so it never
	// collides with Phase 1.5's simpler "certificate" above — same additive,
	// omit-when-nil discipline. No sequencer-side code reads this key yet.
	if validatorCertificate != nil {
		resultData["validator_certificate"] = validatorCertificate
	}
	// The highest period this node has recorded at the height, in either
	// ledger, so the proposer can resume above it (ProposerPeriods). Refusals
	// carry it already; this adds it to every result.
	if hp, ok := highestRecordedPeriod(targetBlockNumber); ok {
		resultData["highest_period"] = hp
	}

	resultJSON, err := json.Marshal(resultData)
	if err != nil {
		voteResultSpan.RecordError(err)
		voteResultSpan.SetAttributes(attribute.String("status", "marshal_failed"))
		duration := time.Since(startTime).Seconds()
		voteResultSpan.SetAttributes(attribute.Float64("duration", duration))
		logger().Error(voteResultSpanCtx, "Failed to marshal result data",
			err,
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("log_file", LOG_FILE),
			ion.String("topic", TOPIC),
			ion.String("function", "MessagePassing.handleVoteResultRequest"))
		// Use raw write — avoids peer.ID UTF-8 marshaling failure.
		writeRawError(s, `{"error":"marshal result failed","vote_result":0}`, config.Delimiter)
		return
	}

	ackMessage := AVCStruct.NewACKBuilder().True_ACK_Message(listenerNode.PeerID, config.Type_ACK_True)
	response := AVCStruct.NewMessageBuilder(nil).
		SetSender(listenerNode.PeerID).
		SetMessage(string(resultJSON)).
		SetTimestamp(time.Now().UTC().Unix()).
		SetACK(ackMessage)

	responseBytes, err := json.Marshal(response)
	if err != nil {
		voteResultSpan.RecordError(err)
		voteResultSpan.SetAttributes(attribute.String("status", "response_marshal_failed"))
		duration := time.Since(startTime).Seconds()
		voteResultSpan.SetAttributes(attribute.Float64("duration", duration))
		logger().Error(voteResultSpanCtx, "Failed to marshal response",
			err,
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("log_file", LOG_FILE),
			ion.String("topic", TOPIC),
			ion.String("function", "MessagePassing.handleVoteResultRequest"))
		// Use raw write — avoids peer.ID UTF-8 marshaling failure.
		writeRawError(s, fmt.Sprintf(`{"error":"response marshal failed","vote_result":%d}`, result), config.Delimiter)
		return
	}

	// Write response with delimiter
	responseWithDelimiter := string(responseBytes) + string(rune(config.Delimiter))
	n, err := s.Write([]byte(responseWithDelimiter))
	if err != nil {
		voteResultSpan.RecordError(err)
		voteResultSpan.SetAttributes(attribute.String("status", "write_failed"))
		duration := time.Since(startTime).Seconds()
		voteResultSpan.SetAttributes(attribute.Float64("duration", duration))
		logger().Error(voteResultSpanCtx, "Failed to write response",
			err,
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("log_file", LOG_FILE),
			ion.String("topic", TOPIC),
			ion.String("function", "MessagePassing.handleVoteResultRequest"))
		return
	}

	// Force flush the stream
	if err := s.CloseWrite(); err != nil {
		voteResultSpan.RecordError(err)
		logger().Warn(voteResultSpanCtx, "Failed to close write side",
			ion.String("error", err.Error()),
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("log_file", LOG_FILE),
			ion.String("topic", TOPIC),
			ion.String("function", "MessagePassing.handleVoteResultRequest"))
	}

	duration := time.Since(startTime).Seconds()
	voteResultSpan.SetAttributes(attribute.Float64("duration", duration), attribute.Int("bytes_written", n), attribute.String("status", "success"))
	logger().Info(voteResultSpanCtx, "Successfully sent vote result to Sequencer",
		ion.Int("result", int(result)),
		ion.String("remote_peer_id", remotePeer.String()),
		ion.Int("bytes_written", n),
		ion.Float64("duration", duration),
		ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
		ion.String("log_file", LOG_FILE),
		ion.String("topic", TOPIC),
		ion.String("function", "MessagePassing.handleVoteResultRequest"))
}

func (lh *ListenerHandler) TriggerForBFTFromSequencer(s network.Stream, message *AVCStruct.Message, buddies []peer.ID) {
	if ListenerHandlerLocal == nil {
		var err error
		ListenerHandlerLocal, err = common.InitializeGRO(GRO.HandleBFTRequestLocal)
		if err != nil {
			logger().Info(context.Background(), "❌ Failed to initialize ListenerHandler local manager: %v")
			return
		}
	}
	defer s.Close()

	logger().Info(context.Background(), "Received BFT trigger from Sequencer", ion.String("message", fmt.Sprintf("%v", message)))

	listenerNode := AVCStruct.NewGlobalVariables().Get_ForListner()
	if listenerNode == nil {
		logger().Error(context.Background(), "Listener node not initialized", fmt.Errorf("not initialized"))
		return
	}

	// Get buddy list from global config or BFT context
	if len(buddies) == 0 {
		logger().Warn(context.Background(), "No buddies found to request vote results")
		return
	}

	logger().Info(context.Background(), "🚀 Triggering BFT across %d buddy nodes")
	logger().Info(context.Background(), "📍 Listener PeerID: %s")
	logger().Info(context.Background(), "📍 Listener Host ID: %s")
	logger().Info(context.Background(), "📋 All buddies received: %v")

	// Filter out self from buddies to avoid "dial to self attempted" error
	filteredBuddies := make([]peer.ID, 0, len(buddies))
	listenerIDStr := listenerNode.PeerID.String()
	listenerHostIDStr := listenerNode.Host.ID().String()

	// Also check PubSubNode peer ID in case it's different
	pubSubNode := AVCStruct.NewGlobalVariables().Get_PubSubNode()
	var currentPeerID peer.ID
	var currentPeerIDStr string
	if pubSubNode != nil {
		currentPeerID = pubSubNode.PeerID
		currentPeerIDStr = currentPeerID.String()
		logger().Info(context.Background(), "📍 PubSub PeerID: %s")
		if pubSubNode.Host != nil {
			logger().Info(context.Background(), "📍 PubSub Host ID: %s")
		}
	} else {
		currentPeerID = listenerNode.PeerID
		currentPeerIDStr = currentPeerID.String()
	}

	for _, b := range buddies {
		buddyIDStr := b.String()
		// Compare against all possible IDs (listener peer, host, pubsub peer and host)
		isListener := buddyIDStr == listenerIDStr
		isListenerHost := buddyIDStr == listenerHostIDStr
		isPubSub := buddyIDStr == currentPeerIDStr

		if !isListener && !isListenerHost && !isPubSub {
			// Also check if it matches PubSub host ID
			isPubSubHost := false
			if pubSubNode != nil && pubSubNode.Host != nil {
				isPubSubHost = buddyIDStr == pubSubNode.Host.ID().String()
			}

			if !isPubSubHost {
				filteredBuddies = append(filteredBuddies, b)
				logger().Info(context.Background(), "✅ Including buddy: %s")
			} else {
				logger().Info(context.Background(), "⚠️ Filtering out self: %s (matches PubSub host)")
			}
		} else {
			matched := ""
			if isListener {
				matched = "listener peer"
			}
			if isListenerHost {
				if matched != "" {
					matched += ", "
				}
				matched += "listener host"
			}
			if isPubSub {
				if matched != "" {
					matched += ", "
				}
				matched += "pubsub"
			}
			logger().Info(context.Background(), "Filtering out self",
				ion.String("buddy", buddyIDStr), ion.String("matches", matched))
		}
	}

	if len(filteredBuddies) == 0 {
		logger().Warn(context.Background(), "No valid buddy nodes - all are self")
		return
	}

	logger().Info(context.Background(), "📊 Filtered to %d valid buddy nodes (excluding self)")

	// Send acknowledgment to sequencer
	ack := AVCStruct.NewACKBuilder().True_ACK_Message(listenerNode.PeerID, config.Type_SubmitVote)
	response := AVCStruct.NewMessageBuilder(nil).
		SetSender(listenerNode.PeerID).
		SetMessage("BFT started across buddies").
		SetTimestamp(time.Now().UTC().Unix()).
		SetACK(ack)
	data, _ := json.Marshal(response)
	data = append(data, byte(config.Delimiter))
	s.Write(data)

	// ✅ Send RequestForVoteResult to all buddies in parallel
	// Track successful responses to ensure we meet the minimum requirement
	responsesReceived := 0
	var responsesMutex sync.Mutex

	responseCh := make(chan bool, len(filteredBuddies))
	wg, err := ListenerHandlerLocal.NewFunctionWaitGroup(context.Background(), GRO.BFTWaitGroup)
	if err != nil {
		logger().Info(context.Background(), "❌ Failed to create waitgroup: %v")
		return
	}

	for _, b := range filteredBuddies {
		buddyID := b
		if err := ListenerHandlerLocal.Go(GRO.BFTSendRequestThread, func(ctx context.Context) error {
			// Use SubmitMessageProtocol because HandleSubmitMessageStream routes Type_VoteResult
			stream, err := listenerNode.Host.NewStream(ctx, buddyID, config.SubmitMessageProtocol)
			if err != nil {
				logger().Info(context.Background(), "❌ Failed to open stream to %s: %v")
				responseCh <- false
				return nil
			}
			defer func() {
				stream.Close()
				logger().Info(context.Background(), "🔌 Closed stream to %s")
			}()

			reqAck := AVCStruct.NewACKBuilder().True_ACK_Message(listenerNode.PeerID, config.Type_VoteResult)
			reqMsg := AVCStruct.NewMessageBuilder(nil).
				SetSender(listenerNode.PeerID).
				SetMessage("RequestForVoteResult").
				SetTimestamp(time.Now().UTC().Unix()).
				SetACK(reqAck)

			reqData, _ := json.Marshal(reqMsg)
			reqData = append(reqData, byte(config.Delimiter))
			if _, err := stream.Write(reqData); err != nil {
				logger().Info(context.Background(), "❌ Failed to send RequestForVoteResult to %s: %v")
				responseCh <- false
				return nil
			}
			logger().Info(context.Background(), "📨 Sent RequestForVoteResult to %s")

			// Wait for the vote result
			readCh := make(chan []byte, 1)
			readErrCh := make(chan error, 1)

			// Read from stream in a goroutine (can't use LocalGRO here as it's a blocking read)
			ListenerHandlerLocal.Go(GRO.BFTSendRequestThread, func(ctx context.Context) error {
				buf := make([]byte, 0)
				tmp := make([]byte, 1024)
				for {
					n, err := stream.Read(tmp)
					if err != nil {
						readErrCh <- err
						close(readCh)
						return nil
					}
					buf = append(buf, tmp[:n]...)
					if bytes.Contains(buf, []byte{byte(config.Delimiter)}) {
						readCh <- bytes.TrimSuffix(buf, []byte{byte(config.Delimiter)})
						return nil
					}
				}
			})

			timeoutTimer := time.NewTimer(5 * time.Second)
			defer timeoutTimer.Stop()

			select {
			case <-ctx.Done():
				logger().Info(context.Background(), "⏳ Context cancelled while waiting for vote result from %s")
				responseCh <- false
				return ctx.Err()
			case payload := <-readCh:
				if payload == nil {
					logger().Info(context.Background(), "⚠️ No response from %s (nil payload)")
					responseCh <- false
					return nil
				}

				logger().Info(context.Background(), "📥 Received payload from %s: %d bytes")
				logger().Info(context.Background(), "📝 Payload content: %s")

				var msg AVCStruct.Message
				if err := json.Unmarshal(payload, &msg); err == nil {
					logger().Info(context.Background(), "✅ Parsed vote result message from %s")
					logger().Info(context.Background(), "Message content: %s")

					// Parse and store the vote result directly
					var resultData map[string]interface{}
					if err := json.Unmarshal([]byte(msg.Message), &resultData); err == nil {
						if result, ok := resultData["result"].(float64); ok {
							voteResult := int8(result)
							Maps.StoreVoteResult(buddyID.String(), voteResult)
							fmt.Printf("✅ Stored vote result for peer %s: %d\n", buddyID.String(), voteResult)
							responsesMutex.Lock()
							responsesReceived++
							count := responsesReceived
							responsesMutex.Unlock()

							// Check if we've reached the minimum requirement
							if count >= config.MaxMainPeers {
								logger().Info(context.Background(), "✅ Reached minimum requirement: %d/%d responses")
							}
							responseCh <- true
							return nil
						}
					}
					logger().Info(context.Background(), "⚠️ Failed to parse vote result from %s")
					responseCh <- false
				} else {
					logger().Info(context.Background(), "⚠️ Invalid response from %s: %s")
					responseCh <- false
				}
			case <-readErrCh:
				logger().Info(context.Background(), "⚠️ Error reading from stream for %s")
				responseCh <- false
			case <-timeoutTimer.C:
				logger().Info(context.Background(), "⏳ Timeout waiting for vote result from %s")
				responseCh <- false
			}
			return nil
		}, local.AddToWaitGroup(GRO.BFTWaitGroup)); err != nil {
			logger().Info(context.Background(), "❌ Failed to start goroutine for buddy %s: %v")
		}
	}

	// Wait for all goroutines to complete
	wg.Wait()
	close(responseCh)

	// Wait for responses and check if we have enough
	for success := range responseCh {
		if !success {
			continue
		}
	}

	responsesMutex.Lock()
	finalCount := responsesReceived
	responsesMutex.Unlock()

	logger().Info(context.Background(), "✅ Collected vote results from %d/%d nodes")

	// Check if we have enough responses for consensus
	if finalCount < config.MaxMainPeers {
		logger().Info(context.Background(), "⚠️ WARNING: Only received %d responses, but need at least %d for consensus")
		logger().Info(context.Background(), "⚠️ This may cause consensus failures. Consider increasing backup nodes.")
	}
}
