package BlockProcessing

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"gossipnode/config"
	"gossipnode/pkg/diskguard"

	"github.com/ethereum/go-ethereum/common"
)

// A low disk refuses the block before any state is read or written, with an
// error wrapping diskguard.ErrLow; a producer completing an already-applied
// block bypasses the guard.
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
