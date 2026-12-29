package messaging

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"gossipnode/Security"
	"gossipnode/config"
	"gossipnode/config/GRO"
	GROHelper "gossipnode/messaging/common"
	"gossipnode/metrics"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// dedupTestBlock returns a block with a valid body and its dedup key, on a
// fresh seen list.
func dedupTestBlock(t *testing.T, height uint64) (*config.ZKBlock, string) {
	t.Helper()
	resetEquivocation()
	dedupMessageCache = mustNewDedupCache(dedupMessageCacheCapacity)
	t.Cleanup(func() { dedupMessageCache = mustNewDedupCache(dedupMessageCacheCapacity) })
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatalf("genkey: %v", err)
	}
	txs := []config.Transaction{signedTx(t, key, 0)}
	blk := &config.ZKBlock{
		BlockHash:    RecomputeBlockHashFromTxs(txs),
		TxnsRoot:     RecomputeTxnsRoot(txs),
		BlockNumber:  height,
		Transactions: txs,
	}
	blk.ConsensusHash = Security.RecomputeBlockHashWithConsensusFields(blk)
	return blk, getBlockDedupID(config.BlockMessage{Type: "zkblock", Block: blk})
}

// collidingMessages are non-block messages that each carry the block's key in
// a field the old key function returned as-is.
func collidingMessages(blockKey string) map[string]config.BlockMessage {
	return map[string]config.BlockMessage{
		"transaction hash":   {Type: "transaction", Data: map[string]string{"transaction_hash": blockKey}},
		"nonce, other type":  {Type: "anything", Nonce: blockKey},
		"zkblock, no block":  {Type: "zkblock", Nonce: blockKey},
		"empty type":         {Nonce: blockKey},
		"cert-only no block": {Type: blockCertMessageType, Nonce: blockKey},
	}
}

// assertBlockStillAdmitted checks the block's key is not on the seen list (so
// the duplicate check lets the block through) and the certificate gate admits it.
func assertBlockStillAdmitted(t *testing.T, blk *config.ZKBlock, blockKey string) {
	t.Helper()
	if isMessageProcessed(blockKey) {
		t.Fatalf("block key %q is on the seen list: the block would be dropped as a duplicate", blockKey)
	}
	good := config.BlockMessage{Type: "zkblock", Block: blk, Data: blockBoundCert(t, blk, "peerA", "peerB", "peerC")}
	if rej := admitZKBlock(context.Background(), good, blockKey); rej != nil {
		t.Fatalf("block not admitted: %s", rej.reason)
	}
	if !isMessageProcessed(blockKey) {
		t.Fatalf("admitted block not marked seen")
	}
}

// countedDrops is how many of msgs the shared path drops at the block-only
// check. A blockless certificate-only envelope returns earlier, at the
// certificate-only step, without touching the seen list either.
func countedDrops(msgs map[string]config.BlockMessage) float64 {
	n := 0
	for _, m := range msgs {
		if m.Type != blockCertMessageType {
			n++
		}
	}
	return float64(n)
}

func unsupportedDrops() float64 {
	return testutil.ToFloat64(metrics.BlocksRejectedCounter.WithLabelValues("unsupported_message", "local"))
}

// Shared receive path: none of the messages marks the block as seen.
func TestNonBlockMessageDoesNotHideBlock(t *testing.T) {
	blk, blockKey := dedupTestBlock(t, 50)
	for name, msg := range collidingMessages(blockKey) {
		if getBlockDedupID(msg) == blockKey {
			t.Fatalf("%s: dedup key equals the block's key %q", name, blockKey)
		}
		HandleReceivedBlockMessage(msg, "peerX", true)
		if isMessageProcessed(blockKey) {
			t.Fatalf("%s: marked the block's key as seen", name)
		}
		if isMessageProcessed(getBlockDedupID(msg)) {
			t.Fatalf("%s: a non-block message entered the seen list", name)
		}
	}
	assertBlockStillAdmitted(t, blk, blockKey)
}

// Gossip off, sequencer pinned: the direct stream does not check the sender
// (validators relay blocks over it), so an unrelated peer reaches the shared
// path. Its non-block messages are dropped there.
func TestNonBlockOverDirectStreamWithGossipOff(t *testing.T) {
	prevGossip := EnableBlockGossip
	EnableBlockGossip = false
	t.Cleanup(func() { EnableBlockGossip = prevGossip })
	withPinnedSequencerID(t, testPeerID(t).String())

	if BlockPropagationLocalGRO == nil { // started at boot on a node
		g, err := GROHelper.InitializeGRO(GRO.BlockPropagationLocal)
		if err != nil {
			t.Fatal(err)
		}
		BlockPropagationLocalGRO = g
	}
	blk, blockKey := dedupTestBlock(t, 51)
	victim, sender := newLoopbackHost(t), newLoopbackHost(t)
	victim.SetStreamHandler(config.BlockPropagationProtocol, HandleBlockStream)
	connect(t, sender, victim)

	msgs := collidingMessages(blockKey)
	before := unsupportedDrops()
	for name, msg := range msgs {
		raw, err := json.Marshal(msg)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		s, err := sender.NewStream(ctx, victim.ID(), config.BlockPropagationProtocol)
		cancel()
		if err != nil {
			t.Fatalf("%s: open stream: %v", name, err)
		}
		if _, err := s.Write(append(raw, '\n')); err != nil {
			t.Fatalf("%s: write: %v", name, err)
		}
		_ = s.Close()
	}
	deadline := time.Now().Add(5 * time.Second)
	want := countedDrops(msgs)
	for unsupportedDrops()-before < want && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(200 * time.Millisecond) // let the certificate-only stream finish too
	assertBlockStillAdmitted(t, blk, blockKey)
	if got := unsupportedDrops() - before; got != want {
		t.Fatalf("direct stream: %v non-block messages dropped as unsupported, want %v", got, want)
	}
}

// Gossip on, no sequencer identity known (non-production): every publisher is
// accepted, and its non-block messages are dropped on the shared path.
func TestNonBlockOverGossipWithNoSequencerIdentity(t *testing.T) {
	prevGossip := EnableBlockGossip
	EnableBlockGossip = true
	t.Cleanup(func() { EnableBlockGossip = prevGossip })
	withPinnedSequencerID(t, "")

	blk, blockKey := dedupTestBlock(t, 52)
	msgs := collidingMessages(blockKey)
	before := unsupportedDrops()
	publisher := testPeerID(t)
	for _, msg := range msgs {
		HandleGossipedBlockMessageFrom(msg, publisher)
	}
	assertBlockStillAdmitted(t, blk, blockKey)
	if got, want := unsupportedDrops()-before, countedDrops(msgs); got != want {
		t.Fatalf("gossip: %v non-block messages dropped as unsupported, want %v", got, want)
	}
}
