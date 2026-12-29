package messaging

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"time"

	"gossipnode/config/GRO"
	GROHelper "gossipnode/messaging/common"

	"github.com/JupiterMetaLabs/ion"
	"github.com/ethereum/go-ethereum/common"
	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"

	BLS_Signer "gossipnode/AVC/BuddyNodes/MessagePassing/BLS_Signer"
	"gossipnode/DB_OPs"
	"gossipnode/Security"
	"gossipnode/config"
	PubSubMessages "gossipnode/config/PubSubMessages"
	"gossipnode/helper"
	"gossipnode/messaging/BlockProcessing"
	"gossipnode/metrics"
)

// Global variables for block propagation
var (
	peerTimeouts     = make(map[string]time.Time)
	peerTimeoutMutex sync.RWMutex
	// immuClient       *config.PooledConnection // unused: declared but never assigned or read
	immuClientOnce sync.Once
	globalHost     host.Host // Add this line
)

// dedupMessageCacheCapacity bounds the exact, bounded dedup cache below
// (JMDN-V3-008). Not a target false-positive rate - there IS no false
// positive with an exact map-backed cache, so this number only trades off
// how far back duplicate detection reaches against memory: an entry older
// than the newest dedupMessageCacheCapacity distinct messages can be evicted
// and, if resent, reprocessed. That is a bounded liveness/efficiency cost,
// never a correctness one - unlike the old Bloom filter, aging an entry out
// here can only cause an occasional redundant reprocessing of a genuine old
// duplicate, never the silent drop of a brand-new valid block.
const dedupMessageCacheCapacity = 50000

// dedupMessageCache replaces the old *bloom.BloomFilter (JMDN-V3-008: fixed
// 10,000-entry/1%-target Bloom filter, never rotated, unsynchronized Test/Add
// - false-positive rate climbed to ~83% by 50,000 inserts and dropped a real
// block as a duplicate on every hit, permanently, with no way to tell a
// collision from a genuine repeat).
//
// hashicorp/golang-lru.Cache is documented thread-safe (internal RWMutex), so
// Contains/Add need no external lock. Initialized directly at package load,
// not lazily behind a nil check - closes both the unsynchronized-init race
// AND the latent nil-pointer risk if anything ever called isMessageProcessed
// before StartBlockPropagationCleanup had run.
var dedupMessageCache = mustNewDedupCache(dedupMessageCacheCapacity)

func mustNewDedupCache(size int) *lru.Cache[string, struct{}] {
	c, err := lru.New[string, struct{}](size)
	if err != nil {
		// Unreachable: size is a positive compile-time constant. lru.New only
		// errors for size <= 0.
		panic(fmt.Sprintf("messaging: dedup cache: %v", err))
	}
	return c
}

// maxBlockStreamBytes caps a single direct block-propagation stream read so a
// peer that opens the stream and streams an endless body (no newline) cannot
// force unbounded allocation → remote OOM. Sized just above the 7 MB gossip
// cap (Pubsub.MaxMessageSize) so any block that fits the gossip path also fits
// the direct stream. blockStreamReadTimeout bounds how long a slow/idle peer may
// hold the read open.
const (
	// maxBlockStreamBytes shares config.MaxBlockMessageBytes with the gossip topic
	// cap so the two transports can never silently diverge on block size.
	maxBlockStreamBytes    = config.MaxBlockMessageBytes
	blockStreamReadTimeout = 30 * time.Second
	// broadcastWriteTimeout bounds every direct-stream write in broadcast.go.
	// Without it a peer that stops draining its yamux receive window parks the
	// writer forever, and BroadcastVoteTrigger's WaitGroup never returns.
	broadcastWriteTimeout = 20 * time.Second
)

// StartBlockPropagationCleanup initializes the GRO and starts the cleanup thread.
func StartBlockPropagationCleanup() {
	if BlockPropagationLocalGRO == nil {
		var err error
		BlockPropagationLocalGRO, err = GROHelper.InitializeGRO(GRO.BlockPropagationLocal)
		if err != nil {
			broadcastLogger().Error(context.Background(), "Failed to initialize BlockPropagationLocalGRO", err)
			return
		}
	}
	BlockPropagationLocalGRO.Go(GRO.BlockPropagationPeersCleanupThread, func(ctx context.Context) error {
		cleanupPeerTimeouts(ctx)
		return nil
	})
}

// Initialize the host when starting the node
func InitBlockPropagation(h host.Host) error {
	globalHost = h // Save the host reference
	var initErr error
	immuClientOnce.Do(func() {
		broadcastLogger().Info(context.Background(), "Block propagation system initialized - connections will be obtained on-demand")
	})

	// Wire the durable equivocation store on EVERY node — equivocation
	// detection runs in validateRemoteBlock on every block-receiving node, not
	// just the sequencer. The DB-backed store acquires its accountsdb connection
	// on demand (first checkEquivocation), so this is safe at init. If unset the
	// detector is in-memory only and does not survive restart.
	if equivocationStore == nil {
		SetEquivocationStore(DBEquivocationStore{})
	}
	return initErr
}

// generateBlockMessageID creates a unique ID for a block message
func generateBlockMessageID(sender, nonce string, timestamp int64) string {
	hasher := sha256.New()
	hasher.Write(fmt.Appendf(nil, "%s-%s-%d", sender, nonce, timestamp))
	hash := base64.URLEncoding.EncodeToString(hasher.Sum(nil))
	return hash[:16] // Return first 16 chars for brevity
}

// cleanupPeerTimeouts periodically removes expired peer timeouts.
// It stops when ctx is cancelled.
func cleanupPeerTimeouts(ctx context.Context) {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			peerTimeoutMutex.Lock()
			now := time.Now().UTC()
			for peerID, until := range peerTimeouts {
				if now.After(until) {
					delete(peerTimeouts, peerID)
				}
			}
			peerTimeoutMutex.Unlock()
		}
	}
}

// isPeerTimedOut checks if a peer is currently timed out
func isPeerTimedOut(peerID string) bool {
	peerTimeoutMutex.RLock()
	defer peerTimeoutMutex.RUnlock()
	timeout, exists := peerTimeouts[peerID]
	if !exists {
		return false
	}
	return time.Now().UTC().Before(timeout)
}

// timeoutPeer sets a timeout for a specific peer
func timeoutPeer(peerID string, duration time.Duration) {
	peerTimeoutMutex.Lock()
	defer peerTimeoutMutex.Unlock()

	peerTimeouts[peerID] = time.Now().UTC().Add(duration)
	broadcastLogger().Info(context.Background(), "Peer timed out for sending an invalid block", ion.String("peer", peerID), ion.String("duration", duration.String()))
}

// isMessageProcessed checks if this message has already been processed.
// Exact (never a false positive) — see dedupMessageCache's doc comment.
func isMessageProcessed(messageID string) bool {
	return dedupMessageCache.Contains(messageID)
}

// markMessageProcessed marks a message as processed.
func markMessageProcessed(messageID string) {
	dedupMessageCache.Add(messageID, struct{}{})
}

// storeMessageInDB is a best-effort message-bookkeeping hook. ImmuDB is
// gone (see the ThebeDB migration, commit 9288ef9); the actual block data
// for a zkblock message is already durably persisted earlier in the same
// caller via DB_OPs.StoreZKBlock (see HandleReceivedBlockMessage). Both
// DB_OPs.Create calls in this function are currently no-ops — Create only
// does real work for the "latest_block"/"header_latest_block" sentinel
// keys (see DB_OPs/thebe_ops.go) — so this function does not persist
// anything today; it exists for its (also currently misleading, see below)
// log line and its call into updateMessageSet. Verified under D-34 item 2:
// moot, not broken — nothing reads the keys this function would have
// written.
func storeMessageInDB(msg config.BlockMessage) error {
	// Determine the key - focus on ZK blocks
	var key string
	if msg.Type == "zkblock" && msg.Block != nil {
		key = fmt.Sprintf("zkblock:%s", msg.Block.BlockHash.Hex())
	} else if msg.Type == "transaction" && msg.Data != nil && msg.Data["transaction_hash"] != "" {
		key = fmt.Sprintf("tx:%s", msg.Data["transaction_hash"])
	} else {
		key = fmt.Sprintf("crdt:nonce:%s", msg.Nonce)
	}

	// Store the message
	if err := DB_OPs.Create(nil, key, msg); err != nil {
		broadcastLogger().Error(context.Background(), "Failed to store message in ThebeDB", err, ion.String("key", key))
		return err
	}

	// Update message set
	if err := updateMessageSet(key); err != nil {
		broadcastLogger().Error(context.Background(), "Failed to update message set", err, ion.String("key", key))
		return err
	}

	broadcastLogger().Debug(context.Background(), "Message bookkeeping call completed (no-op: DB_OPs.Create does not persist this key)", ion.String("key", key), ion.String("type", msg.Type))
	return nil
}

// updateMessageSet is a best-effort per-key marker call. Historically it
// recorded that key had been stored, but DB_OPs.Create is now a no-op for
// any key outside the "latest_block"/"header_latest_block" sentinels (see
// DB_OPs/thebe_ops.go), so today this call persists nothing and always
// returns nil.
//
// D-34 item 2, verified moot, not broken: nothing in the codebase reads a
// "crdt:message_set:*" key, in current code, all git history, or any test
// — the loss of persistence has no observable effect. This one-key-per-call
// shape (O(1)) replaced a single grow-only "crdt:message_set" map that was
// read and rewritten whole on every call (JMDN-V3-008: that map was never
// pruned, so each write's cost grew with the total historical message
// count) — but that map's own read had already been silently failing ever
// since the ThebeDB migration (commit 9288ef9, ~2.5 months before
// JMDN-V3-008), always falling back to a fresh single-entry map, so the
// O(n^2) growth problem JMDN-V3-008 fixed had already stopped occurring by
// the time that refactor landed.
func updateMessageSet(key string) error {
	return DB_OPs.Create(nil, "crdt:message_set:"+key, true)
}

// zkBlockDedupID is the dedup key of a zkblock: its ConsensusHash (D-28,
// see getBlockDedupID).
func zkBlockDedupID(b *config.ZKBlock) string {
	return fmt.Sprintf("zkblock:%s", b.ConsensusHashHex())
}

// getBlockDedupID gets the appropriate ID to use for duplication checking
// against dedupMessageCache.
func getBlockDedupID(msg config.BlockMessage) string {
	// D-28: keyed on ConsensusHash, not BlockHash. BlockHash is transactions-
	// only, so two forks sharing identical transactions but different
	// consensus fields (PrevHash, Period, ...) hash identically and the
	// second one was dropped here as a "duplicate" before checkEquivocation
	// (which also used to key on BlockHash) ever ran — the exact
	// drop-before-check bypass that let an equivocating proposer go
	// undetected. ConsensusHash differs between such forks, so both now
	// reach validation.
	if msg.Type == "zkblock" && msg.Block != nil {
		return zkBlockDedupID(msg.Block)
	}

	// Any other message gets its own key space, so a field it carries can
	// never equal a block's key and mark that block as already seen.
	if msg.Type == "transaction" && msg.Data != nil && msg.Data["transaction_hash"] != "" {
		return "msg:tx:" + msg.Data["transaction_hash"]
	}

	return "msg:nonce:" + msg.Nonce
}

// isBlockMessage reports whether msg is a block message this receive path
// handles: a zkblock that carries a block. The sequencer's broadcast
// (BroadcastBlockToEveryNodeWithExtraData) sends nothing else on the block
// channels; a certificate-only envelope is turned into one of these before
// the check.
func isBlockMessage(msg config.BlockMessage) bool {
	return msg.Type == "zkblock" && msg.Block != nil
}

// HandleBlockStream is the registered direct block-propagation stream handler; it
// feeds HandleReceivedBlockMessage (the shared receive path).
// Priority: FORWARD FIRST, then PROCESS/VALIDATE before STORING
func HandleBlockStream(stream network.Stream) {
	if BlockPropagationLocalGRO == nil {
		var err error
		BlockPropagationLocalGRO, err = GROHelper.InitializeGRO(GRO.BlockPropagationLocal)
		if err != nil {
			broadcastLogger().Error(context.Background(), "Failed to initialize BlockPropagationLocalGRO", err)
			return
		}
	}
	defer stream.Close()

	remotePeer := stream.Conn().RemotePeer().String()
	if isPeerTimedOut(remotePeer) {
		broadcastLogger().Debug(context.Background(), "Ignoring message from timed-out peer", ion.String("peer", remotePeer))
		return
	}

	metrics.MessagesReceivedCounter.WithLabelValues("block", metrics.PeerLabel(remotePeer)).Inc()

	// Bound the read: cap the size (remote-OOM guard, mirrors the 7 MB gossip cap)
	// and set a deadline so a slow/idle peer cannot hold the stream open forever.
	_ = stream.SetReadDeadline(time.Now().Add(blockStreamReadTimeout))
	reader := bufio.NewReader(io.LimitReader(stream, maxBlockStreamBytes))
	messageBytes, err := reader.ReadBytes('\n')
	if err != nil && err != io.EOF {
		broadcastLogger().Error(context.Background(), "Failed to read message bytes", err)
		return
	}

	// Parse the message
	var msg config.BlockMessage
	if err := json.Unmarshal(messageBytes, &msg); err != nil {
		broadcastLogger().Error(context.Background(), "Failed to unmarshal block message", err)
		return
	}

	// With block gossip on, validators never relay blocks over this stream, so
	// the only legitimate direct sender is the sequencer. Enforced when a
	// sequencer is pinned. With gossip off, validators forward blocks here and
	// the sender is a relay; the certificate gate below still applies.
	// A legacy block (legacy follow mode) is authorized against the main
	// sequencer in its own path instead.
	if EnableBlockGossip && (msg.Block == nil || !IsLegacyBlock(msg.Block)) {
		if ok, _ := AuthorizeBlockSender(remotePeer); !ok {
			metrics.BlocksRejectedCounter.WithLabelValues("sender_not_sequencer", "direct").Inc()
			broadcastLogger().Warn(context.Background(), "Dropping direct block message not sent by the pinned sequencer",
				ion.String("peer", remotePeer), ion.String("type", msg.Type))
			return
		}
	}

	HandleReceivedBlockMessage(msg, remotePeer, true)
}

// blockMessageForForward returns a copy of msg whose block the forward
// goroutine can serialize while the apply goroutine, which keeps msg, writes to
// its own block (prepareReceivedBlock sets CommitteeCertificate; apply may set
// other fields). The transactions slice is copied too; what the elements point
// to is not written on either path.
func blockMessageForForward(msg config.BlockMessage) config.BlockMessage {
	if msg.Block == nil {
		return msg
	}
	blk := *msg.Block
	blk.Transactions = slices.Clone(msg.Block.Transactions)
	msg.Block = &blk
	return msg
}

// prepareReceivedBlock is everything that runs on a received, admitted block
// between the gate and apply+store. It must not touch the network: it runs on
// the goroutine that applies the block, so one peer that never answers would
// stop this node applying blocks.
//
// It used to pull contract code from peers first (PrefetchMissingContracts),
// with no read deadline. That pull never served execution: it read and wrote
// contractDB's sharedKVStore, which is never set up, while IsContractTx reads
// the code deploys commit to cas.KV() (main.go, evmexec.Register). So every
// ordinary EIP-1559 transfer made the node ask every peer, and a peer that
// accepted the stream and stayed silent froze block apply (F1).
func prepareReceivedBlock(msg config.BlockMessage) {
	// Persist the committee certificate that already passed
	// verifyBlockCertificate (fail-closed 2f+1) so it survives past this
	// ephemeral gossip envelope and is re-verifiable on sync (P-cert /
	// ThebeSync). Advisory field; does not affect BlockHash. Set BEFORE
	// apply+store so the stored block carries it.
	// Stored form: compact when the block is eligible (derived from
	// the same vote list by the same rule as on the sequencer, so the
	// bytes match), otherwise the vote list as received.
	if cert := msg.Data["bls_results"]; cert != "" {
		msg.Block.CommitteeCertificate = cert
		var responses []BLS_Signer.BLSresponse
		if json.Unmarshal([]byte(cert), &responses) == nil {
			if stored := StoredCertificate(msg.Block, responses); stored != "" {
				msg.Block.CommitteeCertificate = stored
			}
		}
	}
}

// HandleReceivedBlockMessage is the single validate-and-apply path for a received
// block message, shared by both transports: the direct block stream
// (HandleBlockStream, forward=true) and the gossip mesh (forward=false, since the
// pubsub layer re-propagates). It runs dedup, the fail-closed admitZKBlock
// certificate gate, then processes and stores. `forward` gates ONLY the
// direct-stream re-flood; the fail-closed security gate is identical regardless
// of transport.
func HandleReceivedBlockMessage(msg config.BlockMessage, remotePeer string, forward bool) {
	// Legacy follow mode (migration from main): legacy blocks from the main
	// sequencer take their own gate. See legacy_follow.go.
	if msg.Type == "zkblock" && msg.Block != nil && IsLegacyBlock(msg.Block) {
		handleLegacyBlockMessage(msg, remotePeer)
		return
	}

	// Certificate-only finalize (sender: BroadcastBlockToEveryNodeWithExtraData
	// with FinalizeCertOnly): the envelope carries the header + committee
	// certificate but no proof. Substitute the full proposal this node cached at
	// vote-trigger time and continue down the normal, fail-closed zkblock path.
	// The cached proposal is the block the certificate was signed over (same
	// BlockHash / ConsensusHash), so admitZKBlock verifies it exactly as it would
	// the full envelope. If this node never saw the proposal (not on the
	// committee, restarted mid-round) it simply waits for the gossiped full copy;
	// a cert-only envelope is never forwarded.
	if msg.Type == blockCertMessageType {
		if msg.Block == nil {
			return
		}
		cm := PubSubMessages.LookupConsensusMessageByBlockHash(msg.Block.BlockHash.Hex())
		if cm == nil || cm.ZKBlock == nil || cm.ZKBlock.ConsensusHashHex() != msg.Block.ConsensusHashHex() {
			metrics.BlocksRejectedCounter.WithLabelValues("cert_only_no_proposal", "local").Inc()
			broadcastLogger().Info(context.Background(), "cert-only finalize for a block without a cached proposal; waiting for gossip copy",
				ion.String("block_hash", msg.Block.BlockHash.Hex()),
				ion.Uint64("block_number", msg.Block.BlockNumber),
				ion.String("from", remotePeer))
			return
		}
		full := *cm.ZKBlock
		if st := msg.Data["status"]; st != "" {
			full.Status = st
		}
		msg.Block = &full
		msg.Type = "zkblock"
		forward = false
	}

	// Only block messages go further. Anything else is dropped before the
	// duplicate check, so it can neither enter the seen list nor reach the UI.
	if !isBlockMessage(msg) {
		metrics.BlocksRejectedCounter.WithLabelValues("unsupported_message", "local").Inc()
		broadcastLogger().Debug(context.Background(), "Dropping non-block message on the block channel",
			ion.String("type", msg.Type), ion.Bool("has_block", msg.Block != nil), ion.String("from", remotePeer))
		return
	}

	// Check for duplicates
	messageID := getBlockDedupID(msg)
	if isMessageProcessed(messageID) {
		// remotePeer is the transport tag: "gossip:<peer>" for a gossip copy,
		// a bare peer id for a direct-stream copy. This is the dropped (second)
		// copy of a block delivered over both transports.
		//
		// No timeoutPeer here: every block arrives twice by design (gossip +
		// direct), so a duplicate is not misbehaviour. Timing out the sender
		// shut the sequencer's own direct channel for 20 s whenever the gossip
		// copy won the race, and timed out honest relays the same way. A
		// duplicate costs only this cache lookup; a bad block is still timed
		// out by the admitZKBlock rejection below.
		broadcastLogger().Debug(context.Background(), "Duplicate message received",
			ion.String("message_id", messageID), ion.String("from", remotePeer))
		return
	}

	// NOTE: do NOT mark processed here. The dedup store (an exact, bounded
	// LRU, dedupMessageCache) has no "validated" flag: a key added before
	// validation would let an invalid block claiming a genuine block's key mark
	// it as seen, so the genuine block is dropped as a "duplicate" until the
	// entry ages out. Caching happens ONLY after a block validates, in
	// admitZKBlock (post-gate, below).

	// For ZK blocks: fail-closed. A remotely received block must be validated
	// BEFORE it is forwarded, processed, or persisted, and the committee
	// certificate is mandatory. Nothing about an unvalidated remote block may
	// cross into forwarding or state mutation.
	if msg.Type == "zkblock" && msg.Block != nil {
		broadcastLogger().Info(context.Background(), "Received ZK block from peer",
			ion.String("block_hash", msg.Block.BlockHash.Hex()),
			ion.Uint64("block_number", msg.Block.BlockNumber),
			ion.Int("txn_count", len(msg.Block.Transactions)),
			ion.String("from", remotePeer)) // transport tag: "gossip:<peer>" = gossip, bare id = direct

		// A consensus REJECTION notice carries no block to apply. Discard it
		// without processing, and without forwarding an unauthenticated
		// rejection.
		if status, ok := msg.Data["status"]; ok && status == "rejected" {
			broadcastLogger().Info(context.Background(), "Received consensus REJECTION for block - discarding",
				ion.String("block_hash", msg.Block.BlockHash.Hex()))
			helper.NotifyBroadcast(msg)
			return
		}

		// Fail-closed gate — runs synchronously before any side effect. On
		// success admitZKBlock marks the block processed (validate-before-cache);
		// on failure the hash never enters the dedup cache.
		if rej := admitZKBlock(context.Background(), msg, messageID); rej != nil {
			broadcastLogger().Warn(context.Background(), "Rejecting invalid remote block before forward/process/persist",
				ion.Err(rej.err),
				ion.String("reason", rej.reason),
				ion.String("peer", remotePeer),
				ion.Bool("local_fault", rej.localFault),
				ion.String("block_hash", msg.Block.BlockHash.Hex()),
				ion.Uint64("block_number", msg.Block.BlockNumber))
			if rej.localFault {
				// OUR fault, not theirs. Refuse the block — fail-closed is
				// fail-closed — but do not time the peer out and do not tag
				// the metric with their id: this rejection fires for every
				// inbound block while the local dependency is unhealthy, so
				// punishing senders would time out the whole peer set and
				// self-partition the node, and the counter would page an
				// operator about innocent peers instead of the real cause.
				// The "local" label keeps that visible and bounds cardinality.
				metrics.BlocksRejectedCounter.WithLabelValues(rej.reason, "local").Inc()
			} else {
				metrics.BlocksRejectedCounter.WithLabelValues(rej.reason, metrics.PeerLabel(remotePeer)).Inc()
				timeoutPeer(remotePeer, 30*time.Second)
			}
			return // no forward, no mutation, no persistence, NOT cached
		}

		// Block validated and marked processed → forwarding is now safe. The direct
		// re-flood runs ONLY when gossip is off: with gossip on (the default) the
		// pubsub mesh already re-propagates with its own dedup, and every validator
		// also received the block directly from the sequencer, so a direct re-flood
		// to all peers was pure duplication (testnet: 15 validators × 14 peers ×
		// 2.66 MB ≈ 560 MB per block, every copy dropped by dedup on arrival).
		if forward && !EnableBlockGossip && directBlockPropagationEnabled() && msg.Hops < config.MaxHops {
			msg.Hops++
			if globalHost != nil {
				broadcastLogger().Info(context.Background(), "Forwarding validated ZK block to peers",
					ion.String("block_hash", msg.Block.BlockHash.Hex()),
					ion.Uint64("block_number", msg.Block.BlockNumber),
					ion.Int("hops", msg.Hops))

				fwd := blockMessageForForward(msg)
				BlockPropagationLocalGRO.Go(GRO.BlockPropagationForwardThread, func(ctx context.Context) error {
					forwardBlock(globalHost, fwd)
					return nil
				})
			} else {
				broadcastLogger().Error(context.Background(), "Cannot forward block: global host not initialized", errors.New("global host not initialized"))
			}
		}

		// PROCESS AND PERSIST — only reachable after the gate has passed.
		BlockPropagationLocalGRO.Go(GRO.BlockPropagationProcessAndValidateThread, func(ctx context.Context) error {
			// Rejected notices and certificate verification already ran in the
			// fail-closed admitZKBlock gate BEFORE forward/process (v2 receive path).
			// Storage resolves through the process-wide ThebeHandle (nil conn).
			prepareReceivedBlock(msg)

			// Apply + store atomically (D-858): store runs after the fingerprint
			// check and before the block-processed marker; a store failure rolls back
			// the full applied prefix (or, after a contract commit, keeps the block
			// applied and marked), and the block is stored when it arrives again.
			if err := BlockProcessing.ProcessBlockTransactionsAndStore(context.Background(), msg.Block, nil, func() error {
				return DB_OPs.StoreZKBlock(nil, msg.Block)
			}); err != nil {
				broadcastLogger().Error(ctx, "Block apply+store failed - block not applied (rolled back)", err,
					ion.String("block_hash", msg.Block.BlockHash.Hex()))
				return fmt.Errorf("block apply+store failed: %w", err)
			}

			broadcastLogger().Info(ctx, "All transactions processed and block stored",
				ion.String("block_hash", msg.Block.BlockHash.Hex()))

			// Full block stored + processed → advance the tip marker.
			// Monotonic: a replayed/out-of-order block can never regress it.
			// StoreZKBlock no longer writes the marker itself (skeleton safety).
			if _, _, err := DB_OPs.UpdateLatestBlockMonotonic(msg.Block.BlockNumber); err != nil {
				broadcastLogger().Warn(context.Background(), "latest_block monotonic update failed (non-fatal: the next data-complete tip read repairs it)",
					ion.String("error", err.Error()),
					ion.Uint64("block_number", msg.Block.BlockNumber))
			}

			// Receiver-side twin of the hook in broadcast.go's
			// ProcessBlockLocally: record the committed height (slot store
			// and per-round signing ledgers).
			NoteHeightCommitted(msg.Block.BlockNumber)

			// M4 §C/§D + B1 + Stage-F receive side — receiver-side twin of
			// broadcast.go's ProcessBlockLocally, sharing one definition.
			ApplyBlockEntropyEffects(msg.Block)

			// Chain-head checkpoint of this node's own log (receiver-side
			// twin of the hook in broadcast.go). Best-effort.
			NoteCommittedForCheckpoint(msg.Block)

			// M4 §4.4 RevealPush — added 2026-08-20. If this node is on the
			// current epoch's entropy committee and its reveal has not landed
			// in a committed block yet, push it to whoever proposed this one.
			//
			// The target is the pinned sequencer, or msg.Sender only when it
			// is the transport-authenticated peer (revealPushTarget):
			// msg.Sender is unsigned, so a relay could otherwise redirect it.
			// §4.4 requires pushing once per SLOT across the whole reveal
			// window rather than once per epoch, and a committed block is
			// exactly a slot boundary, so this hook is the natural trigger.
			//
			// In a goroutine: a push opens a network stream, and the commit
			// path must never block on a peer. Every no-op case (not seated,
			// no identity, already landed, window closed, we ARE the proposer)
			// is checked inside PushOwnRevealForSlot, so this stays cheap for
			// the P-m nodes that are not on the committee.
			if proposer, ok := revealPushTarget(msg, remotePeer); ok {
				pushSlot := DefaultSlotStore.Current()
				go func() {
					if err := PushOwnRevealForSlot(pushSlot, proposer); err != nil {
						broadcastLogger().Warn(context.Background(), "entropy: RevealPush to the current proposer failed (will retry next slot)",
							ion.String("error", err.Error()),
							ion.Uint64("slot", pushSlot))
					}
				}()
			}

			// Address→tx lookups are served by the ThebeDB SQL projection that
			// the block store above writes synchronously; nothing to index here.

			// Store block message metadata
			if err := storeMessageInDB(msg); err != nil { // msg is a copy, but it's fine
				broadcastLogger().Error(ctx, "Failed to store block message in ThebeDB", err)
			}

			broadcastLogger().Info(ctx, "Block processed and stored successfully",
				ion.String("block_hash", msg.Block.BlockHash.Hex()),
				ion.Uint64("block_number", msg.Block.BlockNumber))
			return nil
		})

		broadcastLogger().Info(context.Background(), "ZKBlock received",
			ion.String("sender", msg.Sender),
			ion.Uint64("block_number", msg.Block.BlockNumber),
			ion.String("block_hash", msg.Block.BlockHash.Hex()),
			ion.Int("txn_count", len(msg.Block.Transactions)))
	}

	// Notify explorer or other UI components
	helper.NotifyBroadcast(msg)
}

// blockRejection carries a machine-readable reason label (for the
// BlocksRejectedCounter metric) alongside the human-readable error.
type blockRejection struct {
	reason string
	err    error
	// localFault marks a rejection caused by THIS node's own infrastructure
	// rather than by anything the sending peer did. The block is still
	// refused — fail-closed is fail-closed — but the peer is not punished for
	// it and the metric is not labelled with their id. See rejectLocal.
	localFault bool
}

// reject builds a *blockRejection with a metric reason and a formatted error.
// Use this for a defect in the BLOCK: the peer sent something invalid.
func reject(reason, format string, args ...interface{}) *blockRejection {
	return &blockRejection{reason: reason, err: fmt.Errorf(format, args...)}
}

// rejectLocal is reject for a fault in THIS NODE, not in the block.
//
// The distinction is not cosmetic. The caller punishes a rejection by timing
// the sending peer out for 30s (HandleReceivedBlockMessage), which drops their
// stream. A local-fault rejection fires on every inbound block for as long as
// the local dependency is unhealthy, so routing it through that path walks the
// entire peer set into timeout and self-partitions the node — turning a
// recoverable storage problem into a network one, while the
// BlocksRejectedCounter blames named honest peers for it.
//
// Introduced with the CON-08/CON-21 equivocation guards, whose rejections can
// only be produced by the local durable store failing. Anything else that
// refuses a block because a LOCAL dependency is unavailable belongs here too.
func rejectLocal(reason, format string, args ...interface{}) *blockRejection {
	r := reject(reason, format, args...)
	r.localFault = true
	return r
}

// admitZKBlock is the validate-before-cache gate: a zkblock hash only enters the
// dedup cache after the block passes fail-closed validation (validateRemoteBlock).
// It marks the block's messageID processed ONLY if validation succeeds. A key in
// the dedup cache (an exact, bounded LRU) means "already handled", so a block's
// key must never enter it before the block is proven valid: otherwise an
// invalid block carrying a genuine block's key would mark it "seen", and the
// genuine block would be dropped when it arrives, until the entry ages out.
// Returns the rejection (nil == admitted and cached).
func admitZKBlock(ctx context.Context, msg config.BlockMessage, messageID string) *blockRejection {
	if rej := validateRemoteBlock(ctx, msg); rej != nil {
		return rej // rejected block does NOT occupy the dedup cache
	}
	// W1: an admitted anchor block fixes the next selection period's pool.
	// The block is already fully validated; a failure here is local (e.g. the
	// DB write) and is logged, not a rejection - the pool is still held in
	// memory and is re-derivable from the stored block.
	if err := RecordCommitteeAnchor(msg.Block); err != nil {
		broadcastLogger().Error(context.Background(), "committee anchor: could not record the pool defined by an admitted anchor block", err,
			ion.Uint64("block_number", msg.Block.BlockNumber))
	}
	markMessageProcessed(messageID)
	return nil
}

// validateRemoteBlock is the fail-closed gate for every remotely received
// zkblock. It MUST pass before the block is forwarded, processed, or
// persisted. It deliberately performs only authenticity / internal-consistency
// checks that do NOT depend on mutable DB state (balances, live nonces), so it
// cannot false-reject an honest block due to the tx-application race that makes
// strict DB-nonce checks unsafe on this path. It recomputes the canonical
// block hash from transaction CONTENTS and binds tx.Hash to contents. The
// remaining deferred check is STARK-proof verification (verifyBlockProof is a
// placeholder while the prover is placeholder-grade).
func validateRemoteBlock(ctx context.Context, msg config.BlockMessage) *blockRejection {
	b := msg.Block
	if b == nil {
		return reject("nil_block", "block is nil")
	}
	if len(b.Transactions) == 0 {
		return reject("empty_block", "block %s has no transactions", b.BlockHash.Hex())
	}

	if rej := validateBlockContents(ctx, b); rej != nil {
		return rej
	}

	// (Proof seam) Hook for ZK/STARK verification, ordered before the
	// certificate check. See verifyBlockProof.
	if err := verifyBlockProof(b); err != nil {
		return reject("invalid_proof", "block %s proof verification failed: %v", b.BlockHash.Hex(), err)
	}

	// (Chain linkage) parent-hash + height + state-root chain, catchup-safe
	// (see checkLinkage).
	if EnforceBlockLinkage {
		if rej := checkLinkage(ctx, b); rej != nil {
			return rej
		}
	}

	// (Consensus-field binding) When the block carries a ConsensusHash it must
	// equal the recompute from its own consensus fields — binds Slot/Period/
	// PrevAggCert/FeeRecipients/CommitteeSnapshotHash so a relay cannot rewrite
	// them post-commit. Runs BEFORE certificate verification so the cert's v4
	// signatures verify against a confirmed-honest ConsensusHash. D-28: a zero
	// value is REJECTED, not skipped — attachAVCConsensusFields stamps one on
	// every block regardless of Period, so an empty ConsensusHash is the
	// dedup/equivocation bypass this fix closes.
	if rej := checkConsensusBinding(b); rej != nil {
		return rej
	}

	// (Committee anchor, W1) An anchor block must carry a seed-signed snapshot
	// that hashes to its CommitteeSnapshotHash (bound by ConsensusHash just
	// above) and never moves the membership epoch backwards; any other block
	// must carry none. See committee_anchor.go.
	if rej := checkCommitteeAnchor(b); rej != nil {
		return rej
	}

	// (Committee certificate) MANDATORY and must reach quorum. Absent or empty
	// bls_results is a rejection, not a pass.
	if rej := verifyBlockCertificate(msg); rej != nil {
		return rej
	}

	// (Fee-recipients recomputation — R5, buddy staking rewards) From
	// consensus.reward_split_from_height, FeeRecipients must equal the value
	// every node independently recomputes from the certifiers in the previous
	// block's stored certificate (as stored on this node; not consensus-bound,
	// see fee_recipients.go), the chain-anchored reward-address map and the
	// committed balances. Rejecting a mismatch closes the redirect attack (a
	// sequencer pointing fees at itself). Placed AFTER verifyBlockCertificate so it runs on a
	// certificate-verified block. FAIL CLOSED on any derive error; a failure
	// to read this node's own inputs, or a recompute this node's own apply
	// may have overtaken, refuses the block without blaming the sender
	// (checkReceivedFeeRecipients). Below the height this is skipped and
	// checkNoFeeRecipients (validateBlockContents) requires an empty split.
	// Catch-up sync runs the same pair (synced_block_validation.go).
	if RewardSplitActive(b.BlockNumber) {
		if rej := checkReceivedFeeRecipients(b); rej != nil {
			return rej
		}
	}

	// (Equivocation) Recorded LAST — only after the block is fully validated —
	// so an unvalidated block cannot enter the height->hash map and cause the
	// genuine block to be rejected. A second, DIFFERENT validated block at a
	// height already seen is a signed fork → rejected.
	// D-28: keyed on ConsensusHash, not BlockHash — see getBlockDedupID's
	// comment above for why BlockHash alone cannot distinguish two forks
	// sharing identical transactions.
	return checkEquivocation(b.BlockNumber, b.ConsensusHashHex())
}

// validateBlockContents runs the stateless checks that bind a block's body to
// its signed transaction contents: the FeeRecipients interlock, per-transaction
// signature (sender recovery), tx-hash-over-contents and value checks, in-block
// nonce ordering, and (with EnforceBodyBinding) BlockHash/TxnsRoot over the
// transactions. Shared by the live receive path (validateRemoteBlock) and the
// sync apply path (ValidateSyncedBlockContents) so the two cannot drift.
func validateBlockContents(ctx context.Context, b *config.ZKBlock) *blockRejection {
	// FeeRecipients handling (buddy staking rewards, docs/STAKING-REWARDS-DESIGN.md),
	// by the block's own height:
	//   - below consensus.reward_split_from_height (always while it is 0): no
	//     block may carry a split. A non-empty one is rejected here; an empty one
	//     is accepted with no recompute.
	//   - from that height: the split is EXPECTED and is checked against the
	//     recompute after the certificate (checkFeeRecipients), so it passes here.
	// Live apply and catch-up apply both credit the block's own split
	// (BlockProcessing.ProcessBlockTransactionsAndStore → config.SplitFee), so a
	// node applying a block either way ends with the same balances.
	if rej := checkNoFeeRecipients(b); rej != nil {
		return rej
	}
	return validateBlockBody(ctx, b)
}

// validateBlockBody is the part of validateBlockContents that binds a block's
// body to its signed transactions: per-transaction signature, tx hash over
// contents, non-negative values, in-block nonce order and (with
// EnforceBodyBinding) BlockHash/TxnsRoot over the transactions. Shared with the
// legacy-follow path, which applies its own FeeRecipients rule.
func validateBlockBody(ctx context.Context, b *config.ZKBlock) *blockRejection {

	// (Signature/chain-ID authenticity) Every transaction must carry a valid
	// signature for the configured chain. CheckSignature recovers the sender via
	// the chain-bound signer and compares it against tx.From; it reads no
	// balances or live nonces, so it is race-free. Because sender ECDSA
	// signatures cannot be produced without the sender's key, a block cannot
	// move another account's assets.
	for i := range b.Transactions {
		tx := b.Transactions[i]
		if tx.From == nil {
			return reject("bad_signature", "tx %d has nil sender", i)
		}
		ok, err := Security.CheckSignature(&tx, ctx)
		if err != nil || !ok {
			return reject("bad_signature", "tx %d (%s) signature invalid: %v", i, tx.Hash.Hex(), err)
		}
		// tx.Hash is a remote-supplied wire field, and canonical body binding
		// (checkBodyBinding) hashes OVER tx.Hash. If it is not verified against the
		// transaction contents, a crafted transaction could carry its own body
		// while copying a certified block's tx.Hash values to reproduce that
		// block's BlockHash and re-present its committee certificate. Require
		// tx.Hash == hash(contents); reject a mismatch.
		if hok, herr := Security.CheckTransactionHash(&tx, ctx); herr != nil || !hok {
			return reject("tx_hash_mismatch", "tx %d hash does not match its contents: %v", i, herr)
		}

		// Reject negative numeric fields on the remote path too. A negative
		// Value/gas field would invert the sender/receiver balance arithmetic in
		// execution, allowing a block to debit an account it should not. The
		// ingress gate (Security.AllChecks) does not cover blocks arriving from
		// peers, so the value gate must be enforced here independently.
		if vok, verr := Security.CheckTransactionValues(&tx); !vok {
			return reject("negative_tx_value", "tx %d has a negative numeric field: %v", i, verr)
		}
	}

	// (In-block nonce consistency) Each sender's nonces must be strictly
	// ascending with no duplicates within the block. Catches replayed / reordered
	// / duplicated transactions without depending on DB state.
	lastNonce := make(map[common.Address]uint64, len(b.Transactions))
	for i := range b.Transactions {
		tx := b.Transactions[i]
		from := *tx.From
		if prev, seen := lastNonce[from]; seen && tx.Nonce <= prev {
			return reject("bad_nonce",
				"tx %d sender %s nonce %d not strictly ascending (prev %d)",
				i, from.Hex(), tx.Nonce, prev)
		}
		lastNonce[from] = tx.Nonce
	}

	// (Canonical body binding) Recompute BlockHash + TxnsRoot from the
	// received transactions and reject a mismatch. The certificate's votes are
	// signed over BlockHash, so this binds the certificate to THIS body: a
	// certified hash cannot be reused over a substituted (even validly-signed)
	// transaction set. Runs BEFORE certificate verification.
	if EnforceBodyBinding {
		if rej := checkBodyBinding(b); rej != nil {
			return rej
		}
		// Bind BlockHash to transaction CONTENTS, not the wire tx.Hash: recompute
		// the block hash from ethTx.Hash() of each tx and reject a mismatch.
		// checkBodyBinding hashes over tx.Hash (now verified per tx above); this
		// is the authoritative contents-based gate and holds even if the per-tx
		// check is ever bypassed.
		if ok, err := Security.CheckBlockHash(b); err != nil || !ok {
			return reject("block_hash_mismatch", "block %s hash does not match tx contents: %v", b.BlockHash.Hex(), err)
		}
	}
	return nil
}

// verifyBlockCertificate enforces a mandatory committee certificate that reaches
// the Byzantine 2f+1 threshold. Verification is delegated to the SINGLE shared
// verifier VerifyCertificate, which:
//   - fails closed via the eligibility source (no source / error / empty set
//     => rejection naming the defect);
//   - verifies each vote as BLOCK-BOUND — a signature over this block's
//     hash, so a vote cannot be reused on another block; legacy "vote:<v>"
//     signatures are accepted only while RejectLegacyVotes is false;
//   - counts only eligible signers (peer_id ∈ live buddy set minus block_buddy);
//   - de-duplicates by peer_id AND bls_pub so one signer cannot be counted more
//     than once toward quorum;
//   - requires 2f+1 over the authenticated committee size (never a simple
//     majority, never the vote count). A single supplied vote cannot finalize.
func verifyBlockCertificate(msg config.BlockMessage) *blockRejection {
	raw, ok := msg.Data["bls_results"]
	if !ok || len(raw) == 0 {
		return reject("no_certificate", "block %s has no committee certificate", msg.Block.BlockHash.Hex())
	}

	var responses []BLS_Signer.BLSresponse
	if err := json.Unmarshal([]byte(raw), &responses); err != nil {
		return reject("malformed_certificate", "malformed bls_results: %v", err)
	}
	if len(responses) == 0 {
		return reject("no_certificate", "empty committee certificate")
	}

	// Routed through VerifyCertificateForRound so the tally can run against the
	// SEATED committee once JMDN_COMMITTEE_V2 is on. With the flag off this is
	// byte-identical to the previous VerifyCertificate call. The round context
	// comes from the block, never the clock - see RoundContextForBlock.
	blockHashHex, consensusHashHex, height := msg.Block.BlockHash.Hex(), msg.Block.ConsensusHashHex(), msg.Block.BlockNumber
	rc := RoundContextForBlock(msg.Block)
	res, err := VerifyCertificateForRound(responses, blockHashHex, consensusHashHex, height, rc)
	res, err = relaxForTrustedSequencer("block_propagation", res, err, responses, blockHashHex, consensusHashHex, height)
	if err != nil {
		// Fail closed: no authenticated committee => cannot verify.
		return reject("committee_source_invalid",
			"refusing consensus participation (fail closed): %v", err)
	}
	if !res.Reached {
		return reject("quorum_not_met",
			"committee quorum not met: %d eligible verified +1 votes, need %d (2f+1 over committee size %d)",
			res.YesVotes, res.Threshold, res.CommitteeSize)
	}
	return nil
}

// forwardBlock sends the block message to all connected peers
func forwardBlock(h host.Host, msg config.BlockMessage) {
	if BlockPropagationLocalGRO == nil {
		var err error
		BlockPropagationLocalGRO, err = GROHelper.InitializeGRO(GRO.BlockPropagationLocal)
		if err != nil {
			broadcastLogger().Error(context.Background(), "Failed to initialize BlockPropagationLocalGRO", err)
			return
		}
	}
	peers := h.Network().Peers()

	// Convert message to JSON
	msgBytes, err := json.Marshal(msg)
	if err != nil {
		broadcastLogger().Error(context.Background(), "Failed to marshal block message", err)
		return
	}
	msgBytes = append(msgBytes, '\n')

	// Track forwarding metrics
	var successCount int
	var successMutex sync.Mutex

	// A dedicated, local WaitGroup — NOT GRO.BlockPropagationForwardWG. That
	// name is also used by sendBlockMessageDirect (broadcast.go), and
	// NewFunctionWaitGroup returns the SAME *sync.WaitGroup for the same name
	// on the same LocalManager (confirmed by reading the orchestrator's own
	// implementation: it looks up an existing group by name before creating
	// one): a peer that never drains its stream here could hold up the
	// sequencer's own direct broadcast too. This path gets its own counter so
	// a stuck relay peer can only ever stall this relay.
	var wg sync.WaitGroup

	// Send to each peer concurrently
	for _, peerID := range peers {
		// Don't send back to the original sender
		if peerID.String() == msg.Sender {
			continue
		}

		peerIDForGoroutine := peerID // Capture peerID in closure to avoid race condition

		wg.Add(1)
		if err := BlockPropagationLocalGRO.Go(GRO.BlockPropagationForwardThread, func(ctx context.Context) error {
			defer wg.Done()

			dialCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			stream, err := h.NewStream(dialCtx, peerIDForGoroutine, config.BlockPropagationProtocol)
			if err != nil {
				broadcastLogger().Debug(ctx, "Failed to open stream", ion.String("peer", peerIDForGoroutine.String()))
				return err
			}
			defer stream.Close()

			// Without a write deadline, a peer that accepts the stream and
			// never reads can block this write indefinitely.
			_ = stream.SetWriteDeadline(time.Now().Add(broadcastWriteTimeout))
			if _, err := stream.Write(msgBytes); err != nil {
				_ = stream.Reset()
				broadcastLogger().Debug(ctx, "Failed to write message", ion.String("peer", peerIDForGoroutine.String()))
				return err
			}

			successMutex.Lock()
			successCount++
			successMutex.Unlock()

			metrics.MessagesSentCounter.WithLabelValues(metrics.ProtocolLabel(msg.Type), metrics.PeerLabel(peerIDForGoroutine.String())).Inc()
			return nil
		}); err != nil {
			wg.Done() // Go() never ran the func — balance the counter we pre-added.
			broadcastLogger().Error(context.Background(), "Failed to start goroutine for block forwarding", err, ion.String("peer", peerIDForGoroutine.String()))
		}
	}

	wg.Wait()

	broadcastLogger().Info(context.Background(), "Block forwarded to peers",
		ion.String("type", msg.Type),
		ion.Int("success", successCount),
		ion.Int("total", len(peers)-1))
}
