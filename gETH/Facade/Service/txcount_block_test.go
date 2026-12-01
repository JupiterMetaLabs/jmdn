package Service

import (
	"context"
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
)

const txCountAddr = "0x0000000000000000000000000000000000000001"

// stubTxCount installs seams: tip 10, current nonce 7, history answers
// 100+block and records the block it was asked for.
func stubTxCount(t *testing.T) *uint64 {
	t.Helper()
	prevTip, prevCur, prevHist := latestBlockNumberFn, currentTxNonceFn, txNonceAtBlockFn
	t.Cleanup(func() { latestBlockNumberFn, currentTxNonceFn, txNonceAtBlockFn = prevTip, prevCur, prevHist })
	latestBlockNumberFn = func(context.Context) (uint64, error) { return 10, nil }
	currentTxNonceFn = func(common.Address) (uint64, error) { return 7, nil }
	asked := new(uint64)
	*asked = ^uint64(0)
	txNonceAtBlockFn = func(_ common.Address, n uint64) (uint64, error) {
		*asked = n
		return 100 + n, nil
	}
	return asked
}

func TestGetTransactionCount_BlockParameter(t *testing.T) {
	cases := []struct {
		block     string
		want      int64
		wantAsked uint64 // ^0 = history not read
	}{
		{"latest", 7, ^uint64(0)},
		{"pending", 7, ^uint64(0)},
		{"", 7, ^uint64(0)},
		{"0xa", 110, 10}, // the tip: history too, never a later block's nonce
		{"0x8", 108, 8},
		{"0x08", 108, 8}, // leading zero, as parseBlockTag accepts
		{"earliest", 100, 0},
		{"0x0", 100, 0},
	}
	for _, c := range cases {
		asked := stubTxCount(t)
		got, err := (&ServiceImpl{}).GetTransactionCount(context.Background(), txCountAddr, c.block)
		if err != nil || got.Cmp(big.NewInt(c.want)) != 0 || *asked != c.wantAsked {
			t.Errorf("%q: got %v, %v (history asked %d); want %d (history asked %d)", c.block, got, err, *asked, c.want, c.wantAsked)
		}
	}
}

func TestGetTransactionCount_RefusesWhatItCannotAnswer(t *testing.T) {
	for _, block := range []string{"0xb", "0x-1", "0x10000000000000000", "12", "0xzz", "bogus"} {
		stubTxCount(t)
		if got, err := (&ServiceImpl{}).GetTransactionCount(context.Background(), txCountAddr, block); err == nil {
			t.Errorf("%q: got %v, want an error", block, got)
		}
	}
}

// A concrete block whose position against the tip cannot be read is an
// error, never the current nonce.
func TestGetTransactionCount_UnreadableTipIsAnError(t *testing.T) {
	stubTxCount(t)
	latestBlockNumberFn = func(context.Context) (uint64, error) { return 0, errors.New("tip unavailable") }
	if got, err := (&ServiceImpl{}).GetTransactionCount(context.Background(), txCountAddr, "0x8"); err == nil {
		t.Fatalf("got %v with an unreadable tip; want an error", got)
	}
}

// A history failure (e.g. index/state mismatch) is returned, not papered over.
func TestGetTransactionCount_HistoryErrorPropagates(t *testing.T) {
	stubTxCount(t)
	txNonceAtBlockFn = func(common.Address, uint64) (uint64, error) { return 0, errors.New("nonce history unavailable") }
	if got, err := (&ServiceImpl{}).GetTransactionCount(context.Background(), txCountAddr, "0x8"); err == nil {
		t.Fatalf("got %v; want the history error", got)
	}
}
