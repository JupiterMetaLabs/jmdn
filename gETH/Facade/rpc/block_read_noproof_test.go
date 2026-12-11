package rpc

// receiptsRoot is Ethereum's receipts trie root over the receipts
// eth_getTransactionReceipt returns, and the RPC block reads
// (DB_OPs.GetZKBlockByNumberForRPC / GetZKBlockByHashForRPC) never read the
// zk_proofs row (the STARK proof, ~2.66 MB on testnet). These tests pin:
//
//   - the root of every fixture block equals types.DeriveSha over the
//     eth_getTransactionReceipt responses of its transactions, decoded with
//     go-ethereum (logs / no logs, tx types 0, 1 and 2, a reverted creation,
//     empty blocks = types.EmptyReceiptsHash);
//   - eth_getBlockByNumber, eth_getBlockByHash and the latest-L1-commit lookup
//     read no proof, with or without transactions;
//   - every response is byte-identical to the one 3d9976d returned, except
//     receiptsRoot (testdata/rpc_outputs_before_receipts_root_change.json);
//   - error semantics: as the full reads, except that a proof read error can no
//     longer fail a block read.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"gossipnode/DB_OPs"
	"gossipnode/config"
	"gossipnode/gETH/Facade/Service"
	Utils "gossipnode/gETH/Facade/Service/utils"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/trie"
)

const legacyEmptyReceiptsRoot = "0x0000000000000000000000000000000000000000000000000000000000000000"

func blockJSON(t *testing.T, zk *config.ZKBlock, full bool) []byte {
	t.Helper()
	b, err := Utils.ConvertZKBlockToBlock(zk)
	if err != nil {
		t.Fatal(err)
	}
	out, err := json.Marshal(marshalBlock(b, full, testChainID))
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// fullReadByNumberJSON is the response built from the full block read (proof
// included), the read eth_getBlockByNumber used before.
func fullReadByNumberJSON(t *testing.T, n uint64, full bool) ([]byte, error) {
	t.Helper()
	zk, err := DB_OPs.GetZKBlockByNumber(nil, n)
	if err != nil {
		return nil, err
	}
	return blockJSON(t, zk, full), nil
}

func rpcBlockFields(t *testing.T, raw []byte) (receiptsRoot string, txHashes []string) {
	t.Helper()
	var b struct {
		ReceiptsRoot string            `json:"receiptsRoot"`
		Transactions []json.RawMessage `json:"transactions"`
	}
	if err := json.Unmarshal(raw, &b); err != nil {
		t.Fatal(err)
	}
	for _, tx := range b.Transactions {
		var h string
		if err := json.Unmarshal(tx, &h); err != nil {
			var obj struct {
				Hash string `json:"hash"`
			}
			if err := json.Unmarshal(tx, &obj); err != nil {
				t.Fatal(err)
			}
			h = obj.Hash
		}
		txHashes = append(txHashes, h)
	}
	return b.ReceiptsRoot, txHashes
}

// rootFromRPCReceipts recomputes a receipts root the way an external client
// would: fetch eth_getTransactionReceipt for every transaction of the block,
// decode each into a go-ethereum receipt, and derive the trie root.
func rootFromRPCReceipts(t *testing.T, txHashes []string) common.Hash {
	t.Helper()
	rs := make(types.Receipts, 0, len(txHashes))
	for _, h := range txHashes {
		var r types.Receipt
		if err := json.Unmarshal(serviceReceiptJSON(t, h), &r); err != nil {
			t.Fatalf("decode receipt %s as a go-ethereum receipt: %v", h, err)
		}
		rs = append(rs, &r)
	}
	return types.DeriveSha(rs, trie.NewStackTrie(nil))
}

// The receiptsRoot of every block (by number and by hash, fullTx false and
// true) is the trie root over the receipts eth_getTransactionReceipt returns.
func TestReceiptsRoot_MatchesRPCReceipts(t *testing.T) {
	f := newFixtureStore()
	useStore(t, f)
	for n := uint64(100); n <= 107; n++ {
		for _, full := range []bool{false, true} {
			byNum, err := serviceByNumberJSON(t, n, full)
			if err != nil {
				t.Fatalf("block %d: %v", n, err)
			}
			byHash, err := serviceByHashJSON(t, f.blocks[n].block.BlockHash, full)
			if err != nil {
				t.Fatalf("block %d by hash: %v", n, err)
			}
			for _, raw := range [][]byte{byNum, byHash} {
				root, txs := rpcBlockFields(t, raw)
				if len(txs) != len(f.blocks[n].txs) {
					t.Fatalf("block %d: %d txs in the response, want %d", n, len(txs), len(f.blocks[n].txs))
				}
				if want := rootFromRPCReceipts(t, txs).Hex(); root != want {
					t.Fatalf("block %d full=%v: receiptsRoot %s, root of its RPC receipts %s", n, full, root, want)
				}
			}
		}
	}
}

// The fixtures cover what the root encodes.
func TestReceiptsRoot_FixtureCoverage(t *testing.T) {
	f := newFixtureStore()
	useStore(t, f)
	seenTypes, logs, noLogs, failed := map[string]bool{}, 0, 0, 0
	for _, n := range fixtureBlocksWithTxs {
		for _, tx := range f.blocks[n].txs {
			var r struct {
				Type   string            `json:"type"`
				Status string            `json:"status"`
				Logs   []json.RawMessage `json:"logs"`
			}
			if err := json.Unmarshal(serviceReceiptJSON(t, tx.TxHash), &r); err != nil {
				t.Fatal(err)
			}
			seenTypes[r.Type] = true
			if len(r.Logs) > 0 {
				logs++
			} else {
				noLogs++
			}
			if r.Status == "0x0" {
				failed++
			}
		}
	}
	if !seenTypes["0x0"] || !seenTypes["0x1"] || !seenTypes["0x2"] || logs == 0 || noLogs == 0 || failed == 0 {
		t.Fatalf("fixtures lack a case: types %v, with logs %d, without %d, failed %d", seenTypes, logs, noLogs, failed)
	}
}

// A block with no transactions has Ethereum's empty receipts root, no longer 32
// zero bytes.
func TestReceiptsRoot_EmptyBlockIsEthereumEmptyRoot(t *testing.T) {
	f := newFixtureStore()
	useStore(t, f)
	const want = "0x56e81f171bcc55a6ff8345e692c0f86e5b48e01b996cadc001622fb5e363b421"
	if types.EmptyReceiptsHash.Hex() != want {
		t.Fatalf("types.EmptyReceiptsHash = %s", types.EmptyReceiptsHash.Hex())
	}
	for _, n := range fixtureBlocksWithoutTxs {
		raw, err := serviceByNumberJSON(t, n, false)
		if err != nil {
			t.Fatal(err)
		}
		if root, _ := rpcBlockFields(t, raw); root != want {
			t.Fatalf("block %d: receiptsRoot %s, want %s", n, root, want)
		}
	}
}

// The root no longer depends on the block's proof.
func TestReceiptsRoot_IndependentOfProof(t *testing.T) {
	f := newFixtureStore()
	useStore(t, f)
	for _, n := range fixtureBlocksWithTxs {
		zk, err := DB_OPs.GetZKBlockByNumber(nil, n)
		if err != nil {
			t.Fatal(err)
		}
		with := blockJSON(t, zk, true)
		zk.StarkProof, zk.ProofHash, zk.Commitment = nil, "", nil
		if without := blockJSON(t, zk, true); !bytes.Equal(with, without) {
			t.Fatalf("block %d: response depends on the proof\nwith:    %s\nwithout: %s", n, with, without)
		}
	}
}

// Every response equals the one 3d9976d returned for the same fixtures, byte
// for byte, except receiptsRoot. The golden file was written by the old code
// (eth_getBlockByNumber / eth_getBlockByHash with fullTx false and true,
// eth_getTransactionReceipt for every transaction, and the latest-L1-commit
// block); its receiptsRoot values are the old keccak(RLP(receipts incl. proof)).
// If the fixtures or an unrelated part of the output change on purpose, this
// test has served its purpose and can be removed with the golden file.
func TestRPCOutputs_OnlyReceiptsRootChanged(t *testing.T) {
	raw, err := os.ReadFile("testdata/rpc_outputs_before_receipts_root_change.json")
	if err != nil {
		t.Fatal(err)
	}
	var before map[string]json.RawMessage
	if err := json.Unmarshal(raw, &before); err != nil {
		t.Fatal(err)
	}
	f := newFixtureStore()
	useStore(t, f)

	now := map[string][]byte{}
	for n := range f.blocks {
		for _, full := range []bool{false, true} {
			b, err := serviceByNumberJSON(t, n, full)
			if err != nil {
				t.Fatal(err)
			}
			now[fmt.Sprintf("byNumber/%d/full=%v", n, full)] = b
			if b, err = serviceByHashJSON(t, f.blocks[n].block.BlockHash, full); err != nil {
				t.Fatal(err)
			}
			now[fmt.Sprintf("byHash/%d/full=%v", n, full)] = b
		}
		for _, tx := range f.blocks[n].txs {
			now[fmt.Sprintf("receipt/%d/%s", n, tx.TxHash)] = serviceReceiptJSON(t, tx.TxHash)
		}
	}
	lb, err := (&Service.ServiceImpl{}).LatestL1CommitBlock(context.Background())
	if err != nil || lb == nil {
		t.Fatalf("LatestL1CommitBlock: %v, %v", lb, err)
	}
	if now["latestL1"], err = json.Marshal(marshalBlock(lb, true, testChainID)); err != nil {
		t.Fatal(err)
	}

	if len(now) != len(before) {
		t.Fatalf("%d outputs now, %d in the golden file", len(now), len(before))
	}
	changedRoots := 0
	for key, got := range now {
		wantRaw, ok := before[key]
		if !ok {
			t.Fatalf("%s: not in the golden file", key)
		}
		var compact bytes.Buffer
		if err := json.Compact(&compact, wantRaw); err != nil {
			t.Fatal(err)
		}
		want := compact.Bytes()
		if strings.HasPrefix(key, "receipt/") {
			if !bytes.Equal(got, want) {
				t.Fatalf("%s changed\n got: %s\nwant: %s", key, got, want)
			}
			if bytes.Contains(got, []byte("zk_proof")) || bytes.Contains(got, []byte("zkProof")) {
				t.Fatalf("%s carries a proof field: %s", key, got)
			}
			continue
		}
		oldRoot, _ := rpcBlockFields(t, want)
		newRoot, txs := rpcBlockFields(t, got)
		if len(txs) == 0 {
			if oldRoot != legacyEmptyReceiptsRoot || newRoot != types.EmptyReceiptsHash.Hex() {
				t.Fatalf("%s: empty-block root %s -> %s", key, oldRoot, newRoot)
			}
		} else if oldRoot == newRoot {
			t.Fatalf("%s: receiptsRoot unchanged (%s)", key, newRoot)
		}
		changedRoots++
		patched := bytes.Replace(want, []byte(`"receiptsRoot":"`+oldRoot+`"`), []byte(`"receiptsRoot":"`+newRoot+`"`), 1)
		if !bytes.Equal(got, patched) {
			t.Fatalf("%s differs from 3d9976d in more than receiptsRoot\n got: %s\nwant: %s", key, got, patched)
		}
	}
	if changedRoots == 0 {
		t.Fatal("no block output compared")
	}
}

// The RPC reads answer exactly as the full reads (proof included) do now, and
// read no proof, by number and by hash, with and without transactions.
func TestRPCBlockRead_IdenticalToFullReadAndNoProofRead(t *testing.T) {
	f := newFixtureStore()
	useStore(t, f)
	for n := uint64(100); n <= 107; n++ {
		hash := f.blocks[n].block.BlockHash
		for _, full := range []bool{false, true} {
			want, err := fullReadByNumberJSON(t, n, full)
			if err != nil {
				t.Fatalf("block %d: full read: %v", n, err)
			}
			zk, err := DB_OPs.GetZKBlockByHash(nil, hash)
			if err != nil {
				t.Fatalf("block %d: full read by hash: %v", n, err)
			}
			wantByHash := blockJSON(t, zk, full)

			f.proofReads.Store(0)
			got, err := serviceByNumberJSON(t, n, full)
			if err != nil {
				t.Fatalf("block %d full=%v: %v", n, full, err)
			}
			gotByHash, err := serviceByHashJSON(t, hash, full)
			if err != nil {
				t.Fatalf("block %d full=%v by hash: %v", n, full, err)
			}
			if r := f.proofReads.Load(); r != 0 {
				t.Fatalf("block %d full=%v: %d proof reads, want 0", n, full, r)
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("block %d full=%v: response differs\n got: %s\nwant: %s", n, full, got, want)
			}
			if !bytes.Equal(gotByHash, wantByHash) {
				t.Fatalf("block %d full=%v by hash: response differs\n got: %s\nwant: %s", n, full, gotByHash, wantByHash)
			}
		}
	}
}

// The DB-level RPC reads never call GetZKProof and return no proof fields.
func TestRPCBlockRead_NeverReadsProof(t *testing.T) {
	f := newFixtureStore()
	useStore(t, f)
	for n := uint64(100); n <= 107; n++ {
		a, err := DB_OPs.GetZKBlockByNumberForRPC(context.Background(), n)
		if err != nil {
			t.Fatalf("block %d: %v", n, err)
		}
		b, err := DB_OPs.GetZKBlockByHashForRPC(context.Background(), f.blocks[n].block.BlockHash)
		if err != nil {
			t.Fatalf("block %d by hash: %v", n, err)
		}
		for _, zk := range []*config.ZKBlock{a, b} {
			if len(zk.StarkProof) != 0 || zk.ProofHash != "" || len(zk.Commitment) != 0 {
				t.Fatalf("block %d: proof fields set", n)
			}
			if len(zk.Transactions) != len(f.blocks[n].txs) {
				t.Fatalf("block %d: %d txs, want %d", n, len(zk.Transactions), len(f.blocks[n].txs))
			}
		}
	}
	if r := f.proofReads.Load(); r != 0 {
		t.Fatalf("GetZKProof called %d times", r)
	}
}

// eth_getBlockByNumber("latest", _, wantL1Commit=true) with a cold cache scans
// back from the tip (107 has txs and no L1, 106 neither, 105 has L1); it
// answers as the full read does and reads no proof. Each scanned block costs
// one L1 finality read; only the hit (105) is read as a block, so its
// transactions are the only ones read (105 has none, so 107's would show).
func TestLatestL1CommitBlock_ColdScanReadsNoProof(t *testing.T) {
	f := newFixtureStore()
	useStore(t, f)
	want, err := fullReadByNumberJSON(t, 105, false)
	if err != nil {
		t.Fatal(err)
	}
	f.proofReads.Store(0)
	f.txReads.Store(0)
	f.l1Reads.Store(0)
	b, err := (&Service.ServiceImpl{}).LatestL1CommitBlock(context.Background())
	if err != nil || b == nil {
		t.Fatalf("LatestL1CommitBlock: %v, %v", b, err)
	}
	got, err := json.Marshal(marshalBlock(b, false, testChainID))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("got %s\nwant %s", got, want)
	}
	if r := f.proofReads.Load(); r != 0 {
		t.Fatalf("%d proof reads", r)
	}
	if r := f.txReads.Load(); r != 1 {
		t.Fatalf("%d GetTransactionsByBlock calls, want 1 (the hit only)", r)
	}
	// 107, 106, 105 tested by the scan, plus the hit's own block read.
	if r := f.l1Reads.Load(); r != 4 {
		t.Fatalf("%d L1 finality reads, want 4", r)
	}
}

// A real L1 finality read error stops the cold scan with an error: it must
// not answer with an older committed block, nor keep querying a failing
// database through the rest of the window.
func TestLatestL1CommitBlock_ColdScanL1ReadErrorIsReturned(t *testing.T) {
	f := newFixtureStore()
	useStore(t, f)
	f.l1Err[106] = errors.New("read l1_finality: i/o timeout")
	f.l1Reads.Store(0)
	b, err := (&Service.ServiceImpl{}).LatestL1CommitBlock(context.Background())
	if err == nil || b != nil {
		t.Fatalf("LatestL1CommitBlock = %v, %v; want the read error", b, err)
	}
	if !strings.Contains(err.Error(), "i/o timeout") {
		t.Fatalf("error %q does not carry the read error", err)
	}
	// 107 (no row), then 106 fails: nothing after it is read.
	if r := f.l1Reads.Load(); r != 2 {
		t.Fatalf("%d L1 finality reads, want 2", r)
	}
}

// The hit block's own L1 re-read (inside the block read) failing must not make
// the scan skip to an older committed block: the scan's read is authoritative.
func TestLatestL1CommitBlock_ColdScanHitReReadErrorKeepsHit(t *testing.T) {
	f := newFixtureStore()
	useStore(t, f)
	want, err := fullReadByNumberJSON(t, 105, false)
	if err != nil {
		t.Fatal(err)
	}
	reads105 := 0
	f.onL1Read = func(n uint64) {
		if n == 105 {
			reads105++
			if reads105 == 2 { // the block read's re-read, after the scan's read
				f.l1Err[105] = errors.New("read l1_finality: i/o timeout")
			}
		}
	}
	b, err := (&Service.ServiceImpl{}).LatestL1CommitBlock(context.Background())
	if err != nil || b == nil {
		t.Fatalf("LatestL1CommitBlock = %v, %v; want block 105", b, err)
	}
	got, err := json.Marshal(marshalBlock(b, false, testChainID))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("got %s\nwant block 105 %s", got, want)
	}
}

// The cold scan is bounded by the request: a cancelled or expired context
// stops it with the context's error instead of reading on through up to
// 10 000 blocks.
func TestLatestL1CommitBlock_ColdScanStopsWithContext(t *testing.T) {
	// 5000 blocks above the only committed one: the scan would reach it.
	newDeepStore := func() *fakeBlockStore {
		f := newFakeBlockStore(5000)
		f.blocks[1] = &blockFixture{block: fixtureBlock(1), l1: fixtureL1(1)}
		return f
	}

	t.Run("already cancelled", func(t *testing.T) {
		f := newDeepStore()
		useStore(t, f)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		b, err := (&Service.ServiceImpl{}).LatestL1CommitBlock(ctx)
		if !errors.Is(err, context.Canceled) || b != nil {
			t.Fatalf("got %v, %v; want context.Canceled", b, err)
		}
		if r := f.l1Reads.Load() + f.txReads.Load(); r != 0 {
			t.Fatalf("%d reads after cancellation", r)
		}
	})

	t.Run("already expired", func(t *testing.T) {
		f := newDeepStore()
		useStore(t, f)
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()
		b, err := (&Service.ServiceImpl{}).LatestL1CommitBlock(ctx)
		if !errors.Is(err, context.DeadlineExceeded) || b != nil {
			t.Fatalf("got %v, %v; want context.DeadlineExceeded", b, err)
		}
		if r := f.l1Reads.Load() + f.txReads.Load(); r != 0 {
			t.Fatalf("%d reads after the deadline", r)
		}
	})

	t.Run("cancelled mid-scan", func(t *testing.T) {
		f := newDeepStore()
		useStore(t, f)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		f.onL1Read = func(uint64) {
			if f.l1Reads.Load() == 3 {
				cancel()
			}
		}
		b, err := (&Service.ServiceImpl{}).LatestL1CommitBlock(ctx)
		if !errors.Is(err, context.Canceled) || b != nil {
			t.Fatalf("got %v, %v; want context.Canceled", b, err)
		}
		if r := f.l1Reads.Load(); r != 3 {
			t.Fatalf("%d L1 finality reads, want the scan to stop after the 3rd", r)
		}
		if r := f.txReads.Load(); r != 0 {
			t.Fatalf("%d transaction reads, want 0 (no hit)", r)
		}
	})

	t.Run("control: uncancelled scan reaches the hit", func(t *testing.T) {
		f := newDeepStore()
		useStore(t, f)
		b, err := (&Service.ServiceImpl{}).LatestL1CommitBlock(context.Background())
		if err != nil || b == nil || b.Header.Number != 1 {
			t.Fatalf("got %+v, %v; want block 1", b, err)
		}
		if r := f.txReads.Load(); r != 1 {
			t.Fatalf("%d transaction reads, want 1", r)
		}
	})
}

// Error semantics are the full read's, except that a proof read error no
// longer fails eth_getBlockByNumber: the proof is not read.
func TestRPCBlockByNumber_Errors(t *testing.T) {
	realErr := errors.New("read zk_proofs: connection reset by peer")

	t.Run("missing block is not found", func(t *testing.T) {
		useStore(t, newFixtureStore())
		_, oldErr := fullReadByNumberJSON(t, 999, false)
		_, newErr := serviceByNumberJSON(t, 999, false)
		if oldErr == nil || newErr == nil {
			t.Fatalf("missing block: old err %v, new err %v; want both errors", oldErr, newErr)
		}
		if o, n := publicErrorMessage(context.Background(), oldErr), publicErrorMessage(context.Background(), newErr); o != "not found" || n != o {
			t.Fatalf("client message: old %q, new %q; want both %q", o, n, "not found")
		}
	})

	t.Run("proof read error no longer fails the read", func(t *testing.T) {
		for _, n := range []uint64{101, 102} {
			f := newFixtureStore()
			useStore(t, f)
			want, err := fullReadByNumberJSON(t, n, true)
			if err != nil {
				t.Fatal(err)
			}
			f.proofErr[n] = realErr
			if _, oldErr := fullReadByNumberJSON(t, n, true); !errors.Is(oldErr, realErr) {
				t.Fatalf("block %d: full read error %v, want the proof read error", n, oldErr)
			}
			got, err := serviceByNumberJSON(t, n, true)
			if err != nil || !bytes.Equal(got, want) {
				t.Fatalf("block %d: got %s, %v; want %s", n, got, err, want)
			}
		}
	})

	t.Run("tx read error drops txs as the full read does", func(t *testing.T) {
		f := newFixtureStore()
		f.txErr[102] = errors.New("read transactions: i/o timeout")
		useStore(t, f)
		for _, full := range []bool{false, true} {
			want, err := fullReadByNumberJSON(t, 102, full)
			if err != nil {
				t.Fatal(err)
			}
			got, err := serviceByNumberJSON(t, 102, full)
			if err != nil || !bytes.Equal(got, want) {
				t.Fatalf("full=%v: got %s, %v; want %s", full, got, err, want)
			}
			if root, txs := rpcBlockFields(t, got); len(txs) != 0 || root != types.EmptyReceiptsHash.Hex() {
				t.Fatalf("full=%v: %d txs, root %s", full, len(txs), root)
			}
		}
	})

	t.Run("L1 read error drops L1 fields as the full read does", func(t *testing.T) {
		f := newFixtureStore()
		f.l1Err[102] = errors.New("read l1_finality: i/o timeout")
		useStore(t, f)
		want, err := fullReadByNumberJSON(t, 102, true)
		if err != nil {
			t.Fatal(err)
		}
		got, err := serviceByNumberJSON(t, 102, true)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("got %s, %v; want %s", got, err, want)
		}
		if bytes.Contains(got, []byte("l1TxHash")) {
			t.Fatalf("l1TxHash present after an L1 read error: %s", got)
		}
	})
}

// By hash: a proof read error never failed the read and still does not; a
// missing hash is an error the handler answers with null.
func TestRPCBlockByHash_Errors(t *testing.T) {
	f := newFixtureStore()
	f.proofErr[102] = errors.New("read zk_proofs: connection reset by peer")
	useStore(t, f)
	hash := f.blocks[102].block.BlockHash
	zk, err := DB_OPs.GetZKBlockByHash(nil, hash)
	if err != nil {
		t.Fatal(err)
	}
	want := blockJSON(t, zk, true)
	got, err := serviceByHashJSON(t, hash, true)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("got %s, %v; want %s", got, err, want)
	}

	missing := hexN("dead", 1, 64)
	if _, err := DB_OPs.GetZKBlockByHash(nil, missing); err == nil {
		t.Fatal("full read found a missing hash")
	}
	if _, err := serviceByHashJSON(t, missing, false); err == nil {
		t.Fatal("RPC read found a missing hash")
	}
}
