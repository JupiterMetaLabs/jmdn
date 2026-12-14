package DB_OPs

// GetReceiptsofBlock used to read the whole block once per transaction, plus
// once for the transaction list: GetTransactionsOfBlock is a full
// GetZKBlockByNumber, and GetReceiptByHash resolves its own block through
// GetTransactionBlock, which is another one. N+1 whole-block reads for a block
// of N transactions.
//
// The cost is not the count. A stored block carries its STARK proof, so every
// one of those reads pulled a multi-megabyte proof out of storage into a fresh
// allocation, and eth_getBlockByNumber reaches here on every call (through
// utils.ConvertZKBlockToBlock, to rebuild the receipts root and logs bloom).
// There is no cap on transactions per block.
//
// These tests pin what the single-read rewrite must preserve — index,
// cumulative gas, block identity — and that no receipt depends on the block's
// proof, so the RPC block reads need not load it at all.
//
// No DB handle is set here, so generateReceiptFromTransaction takes its
// documented fallback path (getHandle errors, the persisted EVM receipt is
// skipped, the reconstruction is used). That is the path a plain value
// transfer takes in production too.

import (
	"reflect"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"gossipnode/config"
)

func blockWithTxs(n int, proof []byte) *config.ZKBlock {
	blk := &config.ZKBlock{
		BlockNumber: 858,
		BlockHash:   common.HexToHash("0xb10c"),
		Status:      "committed",
		StarkProof:  proof,
	}
	for i := 0; i < n; i++ {
		to := common.BigToAddress(common.Big1)
		from := common.BigToAddress(common.Big2)
		blk.Transactions = append(blk.Transactions, config.Transaction{
			Hash:  common.BigToHash(common.Big1),
			Type:  0,
			To:    &to,
			From:  &from,
			Nonce: uint64(i),
		})
	}
	return blk
}

// Index, cumulative gas and block identity must come out exactly as the
// per-hash path produced them: the index is the transaction's position, and
// cumulative gas is the running sum over the block's own transactions.
func TestReceiptsFromOneBlockRead_IndexAndCumulativeGas(t *testing.T) {
	blk := blockWithTxs(3, []byte("proof"))

	crs, err := resolveReceipts(blk, uint64(len(blk.Transactions)-1), nil)
	if err != nil {
		t.Fatal(err)
	}
	used := gasUsedFrom(blk, crs)
	var running uint64
	for i := range blk.Transactions {
		running += used[i]
		r := generateReceiptFromTransaction(&blk.Transactions[i], blk, uint64(i), running, receiptAt(crs, uint64(i)))

		if r.TransactionIndex != uint64(i) {
			t.Fatalf("receipt %d: TransactionIndex = %d", i, r.TransactionIndex)
		}
		if r.BlockHash != blk.BlockHash || r.BlockNumber != blk.BlockNumber {
			t.Fatalf("receipt %d: block identity not carried: %s/%d", i, r.BlockHash.Hex(), r.BlockNumber)
		}
		if r.CumulativeGasUsed != running {
			t.Fatalf("receipt %d: CumulativeGasUsed = %d, want the running sum %d", i, r.CumulativeGasUsed, running)
		}
		if r.CumulativeGasUsed < r.GasUsed {
			t.Fatalf("receipt %d: cumulative %d is below this tx's own %d", i, r.CumulativeGasUsed, r.GasUsed)
		}
	}
}

// A receipt does not carry the block's proof (config.Receipt has no proof
// field) and nothing in it depends on the proof: the receipts built from a
// block with its proof equal those built from the same block without it. The
// RPC block reads (GetZKBlockByNumberForRPC / GetZKBlockByHashForRPC) rely on
// this to skip the proof read.
func TestReceiptsFromOneBlockRead_IndependentOfProof(t *testing.T) {
	with, err := ReceiptsOfStoredBlock(nil, blockWithTxs(4, []byte("a-stark-proof-stands-in-for-megabytes")))
	if err != nil {
		t.Fatal(err)
	}
	without, err := ReceiptsOfStoredBlock(nil, blockWithTxs(4, nil))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(with, without) {
		t.Fatal("receipts depend on the block's proof")
	}
	for i, r := range with {
		if r.ZKStatus != "committed" {
			t.Fatalf("receipt %d: ZKStatus = %q, want the block status", i, r.ZKStatus)
		}
	}
}

// ReceiptsOfStoredBlock is the function the rewrite introduced, so it is the one
// that has to be exercised: the tests above call the per-transaction helper and
// would pass even if this wrapper were wrong. (Review catch — the previous
// empty-block test asserted on a slice the test itself built, so it could not
// fail.)
func TestReceiptsOfStoredBlock(t *testing.T) {
	proof := []byte("a-stark-proof-stands-in-for-megabytes")
	blk := blockWithTxs(3, proof)

	got, err := ReceiptsOfStoredBlock(nil, blk)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("want one receipt per transaction, got %d", len(got))
	}

	var running uint64
	for i, r := range got {
		if r == nil {
			t.Fatalf("receipt %d is nil", i)
		}
		if r.TransactionIndex != uint64(i) {
			t.Fatalf("receipt %d: TransactionIndex = %d — receipts must keep block order", i, r.TransactionIndex)
		}
		if r.BlockHash != blk.BlockHash || r.BlockNumber != blk.BlockNumber {
			t.Fatalf("receipt %d: block identity not carried", i)
		}
		running += reconstructedGasUsed(&blk.Transactions[i])
		if r.CumulativeGasUsed != running {
			t.Fatalf("receipt %d: CumulativeGasUsed = %d, want %d", i, r.CumulativeGasUsed, running)
		}
	}
}

// An empty block yields no receipts — asserted through the function, not
// through a slice the test built.
func TestReceiptsOfStoredBlock_EmptyBlock(t *testing.T) {
	if got, err := ReceiptsOfStoredBlock(nil, blockWithTxs(0, nil)); err != nil || len(got) != 0 {
		t.Fatalf("want no receipts and no error for an empty block, got %d, %v", len(got), err)
	}
}

// A nil block must not panic: GetReceiptsofBlock returns an error before
// reaching here, but the function is exported and callers can get this wrong.
func TestReceiptsOfStoredBlock_NilBlock(t *testing.T) {
	if got, err := ReceiptsOfStoredBlock(nil, nil); got != nil || err != nil {
		t.Fatalf("want nil for a nil block, got %d receipts, %v", len(got), err)
	}
}
