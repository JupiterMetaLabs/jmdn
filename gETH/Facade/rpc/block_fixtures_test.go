package rpc

// Fixture chain and fake store for the RPC block-read tests and benchmarks
// (block_read_noproof_test.go, block_read_bench_test.go). The fake serves the
// handle methods the block and receipt reads use; any other method panics
// (nil embedded interface), so an unexpected read fails the test.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gossipnode/DB_OPs"
	"gossipnode/DB_OPs/store"
	"gossipnode/DB_OPs/thebegateway"
	"gossipnode/config"
	"gossipnode/gETH/Facade/Service"

	"github.com/ethereum/go-ethereum/common"
)

var errNoRows = errors.New("sql: no rows in result set")

// testnetProofSize is the size of a STARK proof on testnet (~2.66 MB).
const testnetProofSize = 2_660_000

// blockFixture is one stored block: its blocks row, transaction rows, proof
// row and L1 finality row (nil = absent), and the persisted EVM receipts of
// its transactions by tx hash.
type blockFixture struct {
	block    *thebegateway.BlockRecord
	txs      []*thebegateway.TransactionRecord
	proof    *thebegateway.ZKProofRecord
	l1       *thebegateway.L1FinalityRecord
	receipts map[string]*store.ContractReceipt
}

type fakeBlockStore struct {
	store.ThebeHandle
	blocks     map[uint64]*blockFixture
	tip        uint64
	proofErr   map[uint64]error // a real (not not-found) proof read error
	txErr      map[uint64]error
	l1Err      map[uint64]error
	receiptErr map[string]error // a real GetContractReceipt read error, by tx hash

	// onL1Read, if set, runs at the start of every GetL1FinalityForBlock.
	onL1Read func(n uint64)

	proofReads atomic.Int64
	txReads    atomic.Int64
	l1Reads    atomic.Int64
}

func newFakeBlockStore(tip uint64) *fakeBlockStore {
	return &fakeBlockStore{blocks: map[uint64]*blockFixture{}, tip: tip,
		proofErr: map[uint64]error{}, txErr: map[uint64]error{}, l1Err: map[uint64]error{},
		receiptErr: map[string]error{}}
}

func (f *fakeBlockStore) GetBlock(_ context.Context, n uint64) (*thebegateway.BlockRecord, error) {
	if fx, ok := f.blocks[n]; ok {
		cp := *fx.block
		return &cp, nil
	}
	return nil, errNoRows
}

func (f *fakeBlockStore) GetBlockByHash(_ context.Context, hash string) (*thebegateway.BlockRecord, error) {
	for _, fx := range f.blocks {
		if fx.block.BlockHash == hash {
			cp := *fx.block
			return &cp, nil
		}
	}
	return nil, errNoRows
}

func (f *fakeBlockStore) GetLatestBlockNumber(context.Context) (uint64, error) { return f.tip, nil }

// GetZKProof returns a fresh copy of the proof, as a database read allocates
// one per call.
func (f *fakeBlockStore) GetZKProof(_ context.Context, n uint64) (*thebegateway.ZKProofRecord, error) {
	f.proofReads.Add(1)
	if err := f.proofErr[n]; err != nil {
		return nil, err
	}
	fx, ok := f.blocks[n]
	if !ok || fx.proof == nil {
		return nil, errNoRows
	}
	cp := *fx.proof
	cp.StarkProof = append([]byte(nil), fx.proof.StarkProof...)
	return &cp, nil
}

func (f *fakeBlockStore) GetTransactionsByBlock(_ context.Context, n uint64) ([]*thebegateway.TransactionRecord, error) {
	f.txReads.Add(1)
	if err := f.txErr[n]; err != nil {
		return nil, err
	}
	fx, ok := f.blocks[n]
	if !ok {
		return nil, nil
	}
	out := make([]*thebegateway.TransactionRecord, len(fx.txs))
	for i, r := range fx.txs {
		cp := *r
		out[i] = &cp
	}
	return out, nil
}

func (f *fakeBlockStore) GetTransaction(_ context.Context, hash string) (*thebegateway.TransactionRecord, error) {
	for _, fx := range f.blocks {
		for _, r := range fx.txs {
			if strings.EqualFold(r.TxHash, hash) {
				cp := *r
				return &cp, nil
			}
		}
	}
	return nil, errNoRows
}

func (f *fakeBlockStore) GetL1FinalityForBlock(_ context.Context, n uint64) (*thebegateway.L1FinalityRecord, error) {
	f.l1Reads.Add(1)
	if f.onL1Read != nil {
		f.onL1Read(n)
	}
	if err := f.l1Err[n]; err != nil {
		return nil, err
	}
	fx, ok := f.blocks[n]
	if !ok || fx.l1 == nil {
		return nil, fmt.Errorf("GetL1FinalityForBlock(%d): %w", n, errNoRows)
	}
	cp := *fx.l1
	return &cp, nil
}

// GetContractReceipt returns a deep copy: the receipt builder stamps block
// context into the logs it is handed.
func (f *fakeBlockStore) GetContractReceipt(_ context.Context, txHash string) (*store.ContractReceipt, error) {
	if err := f.receiptErr[txHash]; err != nil {
		return nil, err
	}
	for _, fx := range f.blocks {
		if r, ok := fx.receipts[txHash]; ok {
			cp := *r
			cp.Logs = append([]config.Log(nil), r.Logs...)
			return &cp, nil
		}
	}
	return &store.ContractReceipt{Found: false}, nil
}

func hexN(prefix string, n uint64, width int) string {
	s := fmt.Sprintf("%s%x", prefix, n)
	return "0x" + strings.Repeat("0", width-len(s)) + s
}

func fixtureBlock(n uint64) *thebegateway.BlockRecord {
	return &thebegateway.BlockRecord{
		BlockNumber:  n,
		BlockHash:    hexN("b", n, 64),
		ParentHash:   hexN("b", n-1, 64),
		Timestamp:    time.Unix(1_765_000_000+int64(n), 0).UTC(),
		TxsRoot:      hexN("7", n, 64),
		StateRoot:    hexN("5", n, 64),
		CoinbaseAddr: "0x00000000000000000000000000000000000000c0",
		ZKVMAddr:     "0x00000000000000000000000000000000000000d0",
		GasLimit:     30_000_000,
		GasUsed:      42_000,
		Status:       1,
		ExtraData:    map[string]any{"extra_data": "jmdn"},
	}
}

func fixtureProof(n uint64, size int) *thebegateway.ZKProofRecord {
	stark := bytes.Repeat([]byte{byte(n), 0xab, 0xcd, 0xef}, (size+3)/4)[:size]
	return &thebegateway.ZKProofRecord{
		BlockNumber: n,
		ProofHash:   hexN("f", n, 64),
		StarkProof:  stark,
		Commitment:  []byte{0, 0, 0, 1, 0, 0, 0, 2},
	}
}

func fixtureL1(n uint64) *thebegateway.L1FinalityRecord {
	return &thebegateway.L1FinalityRecord{Confirmation: hexN("e1", n, 64), L1BlockNumber: 9_000_000 + n, BlockNumbers: []uint64{n}}
}

func legacyTxRecord(n uint64, idx int16) *thebegateway.TransactionRecord {
	to := "0x00000000000000000000000000000000000000bb"
	return &thebegateway.TransactionRecord{
		TxHash: hexN(fmt.Sprintf("a%x", idx), n, 64), BlockNumber: n, TxIndex: idx,
		FromAddr: "0x00000000000000000000000000000000000000aa", ToAddr: &to,
		ValueWei: "1000", Nonce: fmt.Sprint(idx), Type: 0, GasLimit: "21000", GasPriceWei: "35000000000",
		Data: []byte{0xde, 0xad}, SigV: 27, SigR: hexN("1", 1, 64), SigS: hexN("2", 2, 64),
	}
}

func accessListTxRecord(n uint64, idx int16) *thebegateway.TransactionRecord {
	to := "0x00000000000000000000000000000000000000dd"
	return &thebegateway.TransactionRecord{
		TxHash: hexN(fmt.Sprintf("d%x", idx), n, 64), BlockNumber: n, TxIndex: idx,
		FromAddr: "0x00000000000000000000000000000000000000aa", ToAddr: &to,
		ValueWei: "5", Nonce: fmt.Sprint(idx), Type: 1, GasLimit: "50000", GasPriceWei: "36000000000",
		Data: []byte{0x01, 0x00, 0x02}, SigV: 0, SigR: hexN("5", 5, 64), SigS: hexN("6", 6, 64), ChainID: "7000700",
	}
}

func dynamicTxRecord(n uint64, idx int16) *thebegateway.TransactionRecord {
	to := "0x00000000000000000000000000000000000000cc"
	return &thebegateway.TransactionRecord{
		TxHash: hexN(fmt.Sprintf("c%x", idx), n, 64), BlockNumber: n, TxIndex: idx,
		FromAddr: "0x00000000000000000000000000000000000000aa", ToAddr: &to,
		ValueWei: "0", Nonce: fmt.Sprint(idx), Type: 2, GasLimit: "60000",
		MaxFeeWei: "40000000000", MaxPriorityFeeWei: "1000000000",
		SigV: 1, SigR: hexN("3", 3, 64), SigS: hexN("4", 4, 64), ChainID: "7000700",
	}
}

// createTxRecord is a type-2 contract creation (no recipient).
func createTxRecord(n uint64, idx int16) *thebegateway.TransactionRecord {
	return &thebegateway.TransactionRecord{
		TxHash: hexN(fmt.Sprintf("e%x", idx), n, 64), BlockNumber: n, TxIndex: idx,
		FromAddr: "0x00000000000000000000000000000000000000ab",
		ValueWei: "0", Nonce: "7", Type: 2, GasLimit: "900000",
		MaxFeeWei: "40000000000", MaxPriorityFeeWei: "0",
		Data: bytes.Repeat([]byte{0x60, 0x00}, 40),
		SigV: 0, SigR: hexN("7", 7, 64), SigS: hexN("8", 8, 64), ChainID: "7000700",
	}
}

func receiptKey(r *thebegateway.TransactionRecord) string { return common.HexToHash(r.TxHash).Hex() }

// newFixtureStore builds the fixture chain:
//
//	100 no txs, proof, no L1        101 no txs, proof, L1
//	102 legacy + type-2 (EVM logs), proof, L1
//	103 1 legacy tx, no proof row, no L1
//	104 legacy, legacy, type-2, proof, no L1
//	105 no txs, no proof row, L1    106 no txs, proof, no L1 (tip)
//	107 type-1 (2 logs), type-2 create (reverted, no logs), legacy, proof, no L1
//
// Proofs are 4 KiB.
func newFixtureStore() *fakeBlockStore {
	f := newFakeBlockStore(107)
	add := func(n uint64, txs []*thebegateway.TransactionRecord, proof, l1 bool) *blockFixture {
		fx := &blockFixture{block: fixtureBlock(n), txs: txs, receipts: map[string]*store.ContractReceipt{}}
		if proof {
			fx.proof = fixtureProof(n, 4096)
		}
		if l1 {
			fx.l1 = fixtureL1(n)
		}
		f.blocks[n] = fx
		return fx
	}
	add(100, nil, true, false)
	add(101, nil, true, true)
	fx := add(102, []*thebegateway.TransactionRecord{legacyTxRecord(102, 0), dynamicTxRecord(102, 1)}, true, true)
	fx.receipts[receiptKey(fx.txs[1])] = &store.ContractReceipt{
		Found: true, Status: 1, GasUsed: 51_234,
		Logs: []config.Log{{Address: common.HexToAddress("0xcc"), Topics: []common.Hash{common.HexToHash("0x1234")}, Data: []byte{1, 2, 3}}},
	}
	add(103, []*thebegateway.TransactionRecord{legacyTxRecord(103, 0)}, false, false)
	add(104, []*thebegateway.TransactionRecord{legacyTxRecord(104, 0), legacyTxRecord(104, 1), dynamicTxRecord(104, 2)}, true, false)
	add(105, nil, false, true)
	add(106, nil, true, false)
	fx = add(107, []*thebegateway.TransactionRecord{accessListTxRecord(107, 0), createTxRecord(107, 1), legacyTxRecord(107, 2)}, true, false)
	created := common.HexToAddress("0x00000000000000000000000000000000000000ee")
	fx.receipts[receiptKey(fx.txs[0])] = &store.ContractReceipt{
		Found: true, Status: 1, GasUsed: 33_000,
		Logs: []config.Log{
			{Address: common.HexToAddress("0xdd"), Topics: []common.Hash{common.HexToHash("0xaa01"), common.HexToHash("0xaa02")}, Data: nil},
			{Address: common.HexToAddress("0xde"), Topics: nil, Data: bytes.Repeat([]byte{0x42}, 64)},
		},
	}
	fx.receipts[receiptKey(fx.txs[1])] = &store.ContractReceipt{Found: true, Status: 0, GasUsed: 700_000, ContractAddress: &created}
	return f
}

// fixtureBlocksWithTxs and fixtureBlocksWithoutTxs partition newFixtureStore.
var (
	fixtureBlocksWithTxs    = []uint64{102, 103, 104, 107}
	fixtureBlocksWithoutTxs = []uint64{100, 101, 105, 106}
)

// newBenchStore holds one block (number 1000) with ntx type-2 transactions,
// every other one with a persisted receipt carrying a log, and a proof of
// proofSize bytes.
func newBenchStore(ntx, proofSize int) *fakeBlockStore {
	const n = 1000
	f := newFakeBlockStore(n)
	fx := &blockFixture{block: fixtureBlock(n), proof: fixtureProof(n, proofSize), receipts: map[string]*store.ContractReceipt{}}
	for i := 0; i < ntx; i++ {
		r := dynamicTxRecord(n, int16(i))
		fx.txs = append(fx.txs, r)
		if i%2 == 1 {
			fx.receipts[receiptKey(r)] = &store.ContractReceipt{Found: true, Status: 1, GasUsed: 45_000,
				Logs: []config.Log{{Address: common.HexToAddress("0xcc"), Topics: []common.Hash{common.HexToHash("0x99")}, Data: []byte{byte(i)}}}}
		}
	}
	f.blocks[n] = fx
	return f
}

func useStore(tb testing.TB, f *fakeBlockStore) {
	tb.Helper()
	DB_OPs.SetGlobalHandle(f)
	tb.Cleanup(func() { DB_OPs.SetGlobalHandle(nil) })
}

func serviceByNumberJSON(tb testing.TB, n uint64, full bool) ([]byte, error) {
	tb.Helper()
	b, err := (&Service.ServiceImpl{}).BlockByNumber(context.Background(), new(big.Int).SetUint64(n), full)
	if err != nil {
		return nil, err
	}
	out, err := json.Marshal(marshalBlock(b, full, testChainID))
	if err != nil {
		tb.Fatal(err)
	}
	return out, nil
}

func serviceByHashJSON(tb testing.TB, hash string, full bool) ([]byte, error) {
	tb.Helper()
	b, err := (&Service.ServiceImpl{}).BlockByHash(context.Background(), hash, full)
	if err != nil {
		return nil, err
	}
	out, err := json.Marshal(marshalBlock(b, full, testChainID))
	if err != nil {
		tb.Fatal(err)
	}
	return out, nil
}

// serviceReceiptJSON is the eth_getTransactionReceipt result for txHash.
func serviceReceiptJSON(tb testing.TB, txHash string) []byte {
	tb.Helper()
	m, err := (&Service.ServiceImpl{}).ReceiptByHash(context.Background(), txHash)
	if err != nil || m == nil {
		tb.Fatalf("ReceiptByHash(%s): %v, %v", txHash, m, err)
	}
	out, err := json.Marshal(m)
	if err != nil {
		tb.Fatal(err)
	}
	return out
}
