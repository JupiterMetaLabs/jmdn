package rpc

// PP-c5e394: a persisted-receipt (GetContractReceipt) READ ERROR used to be
// treated like a missing receipt, so the block and receipt responses silently
// carried the reconstruction (different status, gasUsed, logs, logsBloom,
// cumulativeGasUsed and receiptsRoot) for that one call. A real read error now
// fails the read; a genuine miss (Found == false, or a not-found error) still
// gets the reconstruction, as before.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"testing"

	"gossipnode/gETH/Facade/Service"
)

// failingReceiptStore is the fixture chain with GetContractReceipt failing for
// block 102's second transaction (index 1, which has a persisted receipt).
func failingReceiptStore(readErr error) (*fakeBlockStore, string, string) {
	f := newFixtureStore()
	tx0, tx1 := f.blocks[102].txs[0], f.blocks[102].txs[1]
	f.receiptErr[receiptKey(tx1)] = readErr
	return f, tx0.TxHash, tx1.TxHash
}

func TestReceiptReadError_FailsBlockAndReceiptReads(t *testing.T) {
	readErr := errors.New("read contract_receipts: connection reset by peer")
	f, tx0, tx1 := failingReceiptStore(readErr)
	useStore(t, newFixtureStore())
	wantTx0 := serviceReceiptJSON(t, tx0)
	useStore(t, f)
	svc := &Service.ServiceImpl{ChainIDValue: int(testChainID.Int64())}
	hd := NewHandlers(svc)

	t.Run("eth_getBlockByNumber returns an error", func(t *testing.T) {
		for _, full := range []bool{false, true} {
			if _, err := serviceByNumberJSON(t, 102, full); !errors.Is(err, readErr) {
				t.Fatalf("full=%v: BlockByNumber error %v, want the receipt read error", full, err)
			}
			resp, _ := hd.Handle(context.Background(), Request{Jsonrpc: "2.0", Method: "eth_getBlockByNumber", Params: []any{"0x66", full}, ID: 1})
			if resp.Error == nil || resp.Result != nil {
				t.Fatalf("full=%v: want a JSON-RPC error, got result %s", full, rawResult(resp.Result))
			}
			// The driver text stays in the node's log, not in the response.
			if strings.Contains(resp.Error.Message, "connection reset") || !strings.HasPrefix(resp.Error.Message, "internal error (ref ") {
				t.Fatalf("full=%v: client message %q", full, resp.Error.Message)
			}
		}
	})

	t.Run("eth_getBlockByHash: service error, handler null as for any read error", func(t *testing.T) {
		hash := f.blocks[102].block.BlockHash
		if _, err := serviceByHashJSON(t, hash, false); !errors.Is(err, readErr) {
			t.Fatalf("BlockByHash error %v, want the receipt read error", err)
		}
		resp, _ := hd.Handle(context.Background(), Request{Jsonrpc: "2.0", Method: "eth_getBlockByHash", Params: []any{hash, false}, ID: 1})
		if resp.Error != nil || resp.Result == nil || string(*resp.Result) != "null" {
			t.Fatalf("want result null, got %+v / %s", resp.Error, rawResult(resp.Result))
		}
	})

	t.Run("eth_getTransactionReceipt errors for the failing index, not before it", func(t *testing.T) {
		m, err := svc.ReceiptByHash(context.Background(), tx1)
		if !errors.Is(err, readErr) || m != nil {
			t.Fatalf("ReceiptByHash(tx1): %v, %v; want the receipt read error, not a reconstructed receipt or null", m, err)
		}
		// Index 0 resolves up to itself only, so the failing read is not made.
		if got := serviceReceiptJSON(t, tx0); !bytes.Equal(got, wantTx0) {
			t.Fatalf("tx0 receipt differs\n got: %s\nwant: %s", got, wantTx0)
		}
	})

	t.Run("other blocks are unaffected", func(t *testing.T) {
		for _, n := range []uint64{101, 104, 107} {
			if _, err := serviceByNumberJSON(t, n, true); err != nil {
				t.Fatalf("block %d: %v", n, err)
			}
		}
	})
}

// The latest-L1-commit scan does not step past a hit whose receipts cannot be
// read: an older block is not the latest L1 commit.
func TestReceiptReadError_LatestL1CommitHitFails(t *testing.T) {
	readErr := errors.New("read contract_receipts: i/o timeout")
	f, _, _ := failingReceiptStore(readErr)
	f.blocks[105].l1 = nil // the scan now reaches 102 (L1, txs) before 101 (L1)
	useStore(t, f)
	b, err := (&Service.ServiceImpl{}).LatestL1CommitBlock(context.Background())
	if !errors.Is(err, readErr) || b != nil {
		t.Fatalf("got %+v, %v; want the receipt read error", b, err)
	}
}

// A genuine miss is unchanged: a not-found ERROR from GetContractReceipt is a
// miss like Found == false, and the responses are byte-identical to the ones
// built when the store reports Found == false.
func TestReceiptReadError_NotFoundErrorStillReconstructs(t *testing.T) {
	baseline := newFixtureStore()
	useStore(t, baseline)
	want := map[string][]byte{}
	for _, n := range fixtureBlocksWithTxs {
		for _, full := range []bool{false, true} {
			b, err := serviceByNumberJSON(t, n, full)
			if err != nil {
				t.Fatal(err)
			}
			want[fmt.Sprintf("%d/%v", n, full)] = b
		}
	}

	f := newFixtureStore()
	misses := 0
	for _, n := range fixtureBlocksWithTxs {
		for _, tx := range f.blocks[n].txs {
			if _, has := f.blocks[n].receipts[receiptKey(tx)]; !has {
				f.receiptErr[receiptKey(tx)] = fmt.Errorf("GetContractReceipt(%s): %w", tx.TxHash, errNoRows)
				misses++
			}
		}
	}
	if misses == 0 {
		t.Fatal("fixtures have no transaction without a persisted receipt")
	}
	useStore(t, f)
	for key, w := range want {
		var n uint64
		var full bool
		if _, err := fmt.Sscanf(key, "%d/%v", &n, &full); err != nil {
			t.Fatal(err)
		}
		got, err := (&Service.ServiceImpl{}).BlockByNumber(context.Background(), new(big.Int).SetUint64(n), full)
		if err != nil {
			t.Fatalf("block %d: %v", n, err)
		}
		gotJSON, err := json.Marshal(marshalBlock(got, full, testChainID))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(gotJSON, w) {
			t.Fatalf("block %d full=%v differs\n got: %s\nwant: %s", n, full, gotJSON, w)
		}
	}
}

func rawResult(m *json.RawMessage) string {
	if m == nil {
		return "<nil>"
	}
	return string(*m)
}
