package adapters_test

import (
	"testing"

	"github.com/JupiterMetaLabs/avc/interfaces"
	"github.com/JupiterMetaLabs/avc/validation"
	"github.com/ethereum/go-ethereum/common"

	"gossipnode/Security"
	"gossipnode/config"
	"gossipnode/consensus/adapters"
	"gossipnode/messaging"
)

// From consensus.header_binding_from_height jmdn's BlockHash also covers
// coinbase, zkvm and timestamp (Security.ExpectedBlockHash). avc must accept
// such a block, and reject it when a header field is changed. Before this,
// avc recomputed the transactions-only hash and rejected every bound block.
func TestParity_HeaderBoundBlock_AvcMatchesJmdn(t *testing.T) {
	Security.SetHeaderBinding(Security.HeaderBindingConfig{FromHeight: 40})
	t.Cleanup(func() { Security.SetHeaderBinding(Security.HeaderBindingConfig{}) })

	cb := common.HexToAddress("0xf06F94A4757fDC4E2C2e25E78f1F1Bc20DFE8655")
	zk := common.HexToAddress("0x00000000000000000000000000000000000000aa")
	mk := func(height uint64, coinbase, zkvm *common.Address) *config.ZKBlock {
		txs := []config.Transaction{tx(0x11), tx(0x22), tx(0x33)}
		b := &config.ZKBlock{
			BlockNumber:  height,
			Transactions: txs,
			TxnsRoot:     messaging.RecomputeTxnsRoot(txs),
			CoinbaseAddr: coinbase,
			ZKVMAddr:     zkvm,
			Timestamp:    1797836209,
		}
		b.BlockHash = Security.ExpectedBlockHash(b, messaging.RecomputeBlockHashFromTxs(txs))
		return b
	}
	v := validation.NewStructuralValidator()
	check := func(name string, b *config.ZKBlock, wantAccept bool) {
		t.Helper()
		verdict, err := v.ValidateBlock(adapters.NewZKBlockAdapter(b), interfaces.DepthStructural)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if verdict.Accept != wantAccept {
			t.Fatalf("%s: accept=%v want %v (%s %s)", name, verdict.Accept, wantAccept, verdict.Reason, verdict.Detail)
		}
	}

	bound := mk(40, &cb, &zk)
	if bound.BlockHash == messaging.RecomputeBlockHashFromTxs(bound.Transactions) {
		t.Fatal("test setup: block 40 must carry the header-bound hash")
	}
	check("bound block at the activation height", bound, true)
	check("bound block, nil addresses", mk(41, nil, nil), true)
	check("below the activation height (txs-only hash)", mk(39, &cb, &zk), true)

	changed := mk(42, &cb, &zk)
	changed.Timestamp++
	check("bound block with changed timestamp", changed, false)

	other := common.HexToAddress("0x0000000000000000000000000000000000000bad")
	swapped := mk(43, &cb, &zk)
	swapped.CoinbaseAddr = &other
	check("bound block with swapped coinbase", swapped, false)

	// Direct hash parity: avc's formula equals jmdn's for the same fields.
	txsHash := messaging.RecomputeBlockHashFromTxs(bound.Transactions)
	got, err := validation.RecomputeHeaderBlockHash(txsHash.Hex(), cb.Bytes(), zk.Bytes(), bound.Timestamp)
	if err != nil {
		t.Fatal(err)
	}
	if want := Security.HeaderBlockHash(txsHash, &cb, &zk, bound.Timestamp).Hex(); got != want {
		t.Fatalf("avc %s != jmdn %s", got, want)
	}
}
