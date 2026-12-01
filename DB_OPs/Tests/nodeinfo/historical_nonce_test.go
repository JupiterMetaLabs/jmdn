// Verifies eth_getTransactionCount-at-block-N (DB_OPs.GetTxNonceAtBlock):
// the applied TxNonce is the truth; the transactions projection only places
// the sender's outgoing txs by height, and a projection that disagrees with
// the applied nonce refuses history instead of guessing.
package nodeinfo_test

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"strings"
	"testing"

	"gossipnode/DB_OPs"
	"gossipnode/DB_OPs/store"

	"github.com/ethereum/go-ethereum/common"
)

type sentTx struct{ block, nonce uint64 }

// nonceHandle: tip 20. sent holds each sender's outgoing txs, ascending.
// onAccountRead, when set, runs after each account read (to simulate a block
// landing between the account read and the index probe).
type nonceHandle struct {
	store.ThebeHandle
	txNonce       map[common.Address]uint64
	sent          map[common.Address][]sentTx
	probes        int
	accountReads  int
	onAccountRead func(h *nonceHandle)
}

func (h *nonceHandle) GetLatestBlockNumber(context.Context) (uint64, error) { return 20, nil }

func (h *nonceHandle) GetAccount(_ context.Context, address string) (*store.Account, error) {
	a := common.HexToAddress(address)
	n, ok := h.txNonce[a]
	h.accountReads++
	if h.onAccountRead != nil {
		defer h.onAccountRead(h)
	}
	if !ok {
		// The SQL-backed store's missing-row shape (IsNotFound matches it).
		return nil, fmt.Errorf("get account %s: %w", address, sql.ErrNoRows)
	}
	return &store.Account{Address: a, Balance: "0", TxNonce: n}, nil
}

func (h *nonceHandle) GetSentTxNonceHighWater(_ context.Context, address string, atOrBelow uint64) (uint64, uint64, bool, error) {
	h.probes++
	if atOrBelow > math.MaxInt64 {
		return 0, 0, false, fmt.Errorf("height %d overflows BIGINT (lib/pq rejects it)", atOrBelow)
	}
	if address != common.HexToAddress(address).Hex() {
		return 0, 0, false, fmt.Errorf("from_addr is stored checksummed; got %s", address)
	}
	// Same contract as the SQL: newest block and highest nonce at or below.
	var lastBlock, maxNonce uint64
	found := false
	for _, tx := range h.sent[common.HexToAddress(address)] {
		if tx.block > atOrBelow {
			continue
		}
		if !found || tx.block > lastBlock {
			lastBlock = tx.block
		}
		if !found || tx.nonce > maxNonce {
			maxNonce = tx.nonce
		}
		found = true
	}
	return lastBlock, maxNonce, found, nil
}

var (
	nonceSender = common.HexToAddress("0x5555555555555555555555555555555555555555")
	nonceIdle   = common.HexToAddress("0x6666666666666666666666666666666666666666")
	nonceGapper = common.HexToAddress("0x7777777777777777777777777777777777777777")
	nonceLost   = common.HexToAddress("0x8888888888888888888888888888888888888888")
)

func setupNonce(t *testing.T) *nonceHandle {
	t.Helper()
	h := &nonceHandle{
		txNonce: map[common.Address]uint64{
			nonceSender: 3, // sent nonces 0,1,2 at blocks 5, 9, 15
			nonceIdle:   0, // receives only
			nonceGapper: 8, // sent 0 at block 4, then a future nonce 7 at block 12
			nonceLost:   5, // applied 5, but the projection only has nonce 2
		},
		sent: map[common.Address][]sentTx{
			nonceSender: {{5, 0}, {9, 1}, {15, 2}},
			nonceGapper: {{4, 0}, {12, 7}},
			nonceLost:   {{6, 2}},
		},
	}
	DB_OPs.SetGlobalHandle(h)
	t.Cleanup(func() { DB_OPs.SetGlobalHandle(nil) })
	return h
}

func nonceAt(t *testing.T, a common.Address, block uint64) uint64 {
	t.Helper()
	n, err := DB_OPs.GetTxNonceAtBlock(a, block)
	if err != nil {
		t.Fatalf("GetTxNonceAtBlock(%s, %d): %v", a.Hex(), block, err)
	}
	return n
}

func TestHistoricalNonce_Sender(t *testing.T) {
	setupNonce(t)
	for _, c := range []struct{ block, want uint64 }{
		{0, 0}, {4, 0}, {5, 1}, {8, 1}, {9, 2}, {14, 2}, {15, 3}, {19, 3}, {20, 3}, {25, 3},
	} {
		if got := nonceAt(t, nonceSender, c.block); got != c.want {
			t.Errorf("sender at block %d: got %d, want %d", c.block, got, c.want)
		}
	}
}

// Nothing sent after N: the applied nonce answers, without the second probe.
func TestHistoricalNonce_NothingSentSinceIsExactAndCheap(t *testing.T) {
	h := setupNonce(t)
	if got := nonceAt(t, nonceSender, 17); got != 3 {
		t.Fatalf("got %d, want 3", got)
	}
	if h.probes != 1 {
		t.Fatalf("index probes = %d, want 1", h.probes)
	}
	if got := nonceAt(t, nonceIdle, 3); got != 0 {
		t.Fatalf("receive-only account: got %d, want 0", got)
	}
}

// A committed future nonce jumps the account; history follows the jump.
func TestHistoricalNonce_FutureNonceGap(t *testing.T) {
	setupNonce(t)
	for _, c := range []struct{ block, want uint64 }{{3, 0}, {4, 1}, {11, 1}, {12, 8}, {20, 8}} {
		if got := nonceAt(t, nonceGapper, c.block); got != c.want {
			t.Errorf("gapper at block %d: got %d, want %d", c.block, got, c.want)
		}
	}
}

// A projection that disagrees with the applied nonce refuses history at
// every concrete height ("latest" is answered from applied state by the
// service, without this function).
func TestHistoricalNonce_ProjectionMismatchRefuses(t *testing.T) {
	setupNonce(t)
	for _, n := range []uint64{10, 20} {
		if _, err := DB_OPs.GetTxNonceAtBlock(nonceLost, n); err == nil || !strings.Contains(err.Error(), "nonce history unavailable") {
			t.Fatalf("block %d: want a nonce-history-unavailable error, got %v", n, err)
		}
	}
}

func TestHistoricalNonce_UnknownAccountIsZero(t *testing.T) {
	setupNonce(t)
	if got := nonceAt(t, common.HexToAddress("0x9999999999999999999999999999999999999999"), 7); got != 0 {
		t.Fatalf("unknown account: got %d, want 0", got)
	}
}

// A block landing between the account read and the index probe (the tx row
// is visible, the account read was older) is retried, not refused.
func TestHistoricalNonce_BlockLandingMidReadIsRetried(t *testing.T) {
	h := setupNonce(t)
	h.onAccountRead = func(h *nonceHandle) {
		if h.accountReads == 1 { // after the first read, block 21 lands
			h.sent[nonceSender] = append(h.sent[nonceSender], sentTx{21, 3})
			h.txNonce[nonceSender] = 4
		}
	}
	if got := nonceAt(t, nonceSender, 10); got != 2 {
		t.Fatalf("at block 10: got %d, want 2", got)
	}
	if h.accountReads != 2 {
		t.Fatalf("account reads = %d, want 2 (one retry)", h.accountReads)
	}
}

// A tx above the last tip read does not shift the answer for a past block:
// no tip snapshot is used ("sent after N" comes from the index).
func TestHistoricalNonce_TxAboveTipStillExact(t *testing.T) {
	h := setupNonce(t)
	h.sent[nonceSender] = append(h.sent[nonceSender], sentTx{21, 3}) // tip reports 20
	h.txNonce[nonceSender] = 4
	for _, c := range []struct{ block, want uint64 }{{15, 3}, {20, 3}, {21, 4}} {
		if got := nonceAt(t, nonceSender, c.block); got != c.want {
			t.Errorf("at block %d: got %d, want %d", c.block, got, c.want)
		}
	}
}

// A persistent mismatch is refused after exactly one retry.
func TestHistoricalNonce_PersistentMismatchRetriedOnce(t *testing.T) {
	h := setupNonce(t)
	if _, err := DB_OPs.GetTxNonceAtBlock(nonceLost, 10); err == nil {
		t.Fatal("want an error")
	}
	if h.accountReads != 2 || h.probes != 2 {
		t.Fatalf("account reads %d, probes %d; want 2 and 2", h.accountReads, h.probes)
	}
}

// Mainnet shape (europe-southwest1, 2026-12-01): lower and repeated nonces
// committed after higher ones. Applied TxNonce is the running max + 1, and so
// is history; the newest row's nonce would be wrong.
func TestHistoricalNonce_OutOfOrderNoncesFollowTheMaximum(t *testing.T) {
	h := setupNonce(t)
	a := common.HexToAddress("0x451e9eF6bfe7d2F9ea045f9F6c21222768989E0E")
	b := common.HexToAddress("0x22D03419bB173CF8A1fDBbC887d27f13B492C98A")
	h.txNonce[a], h.txNonce[b] = 898, 385
	h.sent[a] = []sentTx{{2195, 897}, {2196, 897}, {2202, 122}}
	h.sent[b] = []sentTx{{2200, 384}, {2202, 380}}
	for _, c := range []struct {
		who         common.Address
		block, want uint64
	}{
		{a, 2194, 0}, {a, 2195, 898}, {a, 2201, 898}, {a, 2202, 898}, {a, 20, 0},
		{b, 2199, 0}, {b, 2200, 385}, {b, 2202, 385},
	} {
		got, err := DB_OPs.GetTxNonceAtBlock(c.who, c.block)
		if err != nil || got != c.want {
			t.Errorf("%s at %d: got %d, %v; want %d", c.who.Hex()[:8], c.block, got, err, c.want)
		}
	}
}
