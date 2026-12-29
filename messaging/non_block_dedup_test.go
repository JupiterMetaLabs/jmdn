package messaging

import (
	"context"
	"testing"

	"gossipnode/Security"
	"gossipnode/config"

	"github.com/ethereum/go-ethereum/crypto"
)

// A message on the block channel that is not a block, whatever its fields
// hold, never marks a block as seen: the block that follows still reaches the
// certificate gate and is admitted.
func TestNonBlockMessageDoesNotHideBlock(t *testing.T) {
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
		BlockNumber:  50,
		Transactions: txs,
	}
	blk.ConsensusHash = Security.RecomputeBlockHashWithConsensusFields(blk)
	blockKey := getBlockDedupID(config.BlockMessage{Type: "zkblock", Block: blk})

	sent := map[string]config.BlockMessage{
		"transaction hash":   {Type: "transaction", Data: map[string]string{"transaction_hash": blockKey}},
		"nonce, other type":  {Type: "anything", Nonce: blockKey},
		"zkblock, no block":  {Type: "zkblock", Nonce: blockKey},
		"empty type":         {Nonce: blockKey},
		"cert-only no block": {Type: blockCertMessageType, Nonce: blockKey},
	}
	for name, msg := range sent {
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

	good := config.BlockMessage{Type: "zkblock", Block: blk, Data: blockBoundCert(t, blk, "peerA", "peerB", "peerC")}
	if rej := admitZKBlock(context.Background(), good, blockKey); rej != nil {
		t.Fatalf("block not admitted after the non-block messages: %s", rej.reason)
	}
	if !isMessageProcessed(blockKey) {
		t.Fatalf("admitted block not marked seen")
	}
}
