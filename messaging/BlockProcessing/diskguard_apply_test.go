package BlockProcessing

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"gossipnode/DB_OPs"
	"gossipnode/config"
	"gossipnode/pkg/diskguard"

	"github.com/ethereum/go-ethereum/common"
)

// A low disk refuses the block before any state is written (only the
// already-processed marker is read), with an error wrapping diskguard.ErrLow;
// a producer completing an already-applied block bypasses the guard.
func TestProcessBlock_DiskGuard(t *testing.T) {
	resetApplyHaltForTest(t)
	calls := 0
	prev := diskCheck
	diskCheck = func() error {
		calls++
		return fmt.Errorf("%w: test volume", diskguard.ErrLow)
	}
	t.Cleanup(func() { diskCheck = prev })

	coinbase, zkvm := acctA, acctZ
	blk := &config.ZKBlock{BlockNumber: 5, BlockHash: common.HexToHash("0xd5"), CoinbaseAddr: &coinbase, ZKVMAddr: &zkvm}

	m := withMemAccounts(t, nil)
	if err := ProcessBlockTransactions(context.Background(), blk, nil); !errors.Is(err, diskguard.ErrLow) {
		t.Fatalf("want ErrLow, got %v", err)
	}
	if calls != 1 || m.writes() != 0 {
		t.Fatalf("guard calls %d, writes %d; want 1 and 0", calls, m.writes())
	}

	err := ProcessBlockTransactions(diskguard.WithBypass(context.Background()), blk, nil)
	if errors.Is(err, diskguard.ErrLow) || calls != 1 {
		t.Fatalf("bypass: guard called %d times, err %v; want no guard call", calls, err)
	}
}

// A duplicate of an already-applied block is answered "already applied"
// (nil), not ErrLow: the guard runs after the already-processed check.
func TestProcessBlock_DiskGuardAfterDuplicateCheck(t *testing.T) {
	resetApplyHaltForTest(t)
	calls := 0
	prev := diskCheck
	diskCheck = func() error {
		calls++
		return fmt.Errorf("%w: test volume", diskguard.ErrLow)
	}
	t.Cleanup(func() { diskCheck = prev })

	coinbase, zkvm := acctA, acctZ
	blk := &config.ZKBlock{BlockNumber: 6, BlockHash: common.HexToHash("0xd6"), CoinbaseAddr: &coinbase, ZKVMAddr: &zkvm}
	m := withMemAccounts(t, nil)
	if err := m.PutSyncKV(DB_OPs.BlockProcessedKey(blk.BlockHash.Hex()), []byte("1")); err != nil {
		t.Fatal(err)
	}
	if err := ProcessBlockTransactions(context.Background(), blk, nil); err != nil {
		t.Fatalf("duplicate of an applied block: want nil, got %v", err)
	}
	if calls != 0 || m.writes() != 0 {
		t.Fatalf("guard calls %d, writes %d; want 0 and 0", calls, m.writes())
	}
}
