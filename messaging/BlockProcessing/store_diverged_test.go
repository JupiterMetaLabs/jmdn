package BlockProcessing

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	thebedb "github.com/JupiterMetaLabs/ThebeDB"
	"github.com/ethereum/go-ethereum/common"

	"gossipnode/config"
)

// A store latched as diverged (thebedb.ErrDiverged) halts block apply before
// anything is written, records the halt with the reason, and keeps refusing.
func TestProcessBlock_StoreDivergedHalts(t *testing.T) {
	recorded := resetApplyHaltForTest(t)
	prev := storeDiverged
	storeDiverged = func() error { return fmt.Errorf("%w: seq 41: no space left on device", thebedb.ErrDiverged) }
	t.Cleanup(func() { storeDiverged = prev })

	coinbase, zkvm := acctA, acctZ
	blk := &config.ZKBlock{BlockNumber: 7, BlockHash: common.HexToHash("0xd7"), CoinbaseAddr: &coinbase, ZKVMAddr: &zkvm}
	m := withMemAccounts(t, nil)
	err := ProcessBlockTransactions(context.Background(), blk, nil)
	if !errors.Is(err, ErrApplyHalted) || !errors.Is(err, thebedb.ErrDiverged) {
		t.Fatalf("want ErrApplyHalted wrapping thebedb.ErrDiverged, got %v", err)
	}
	if m.writes() != 0 {
		t.Fatalf("writes %d, want 0", m.writes())
	}
	if !strings.Contains(*recorded, "store diverged") || !strings.Contains(*recorded, "rebuilt") {
		t.Fatalf("recorded halt %q does not say the store diverged", *recorded)
	}

	// The halt is recorded, so it holds even once the check no longer fires
	// (a restart on a store New could still open).
	storeDiverged = func() error { return nil }
	simulateRestart()
	if err := ProcessBlockTransactions(context.Background(), blk, nil); !errors.Is(err, ErrApplyHalted) {
		t.Fatalf("after restart: want ErrApplyHalted, got %v", err)
	}
}

// A consistent store does not halt.
func TestHaltIfStoreDiverged_Consistent(t *testing.T) {
	recorded := resetApplyHaltForTest(t)
	prev := storeDiverged
	storeDiverged = func() error { return nil }
	t.Cleanup(func() { storeDiverged = prev })
	if err := HaltIfStoreDiverged(nil); err != nil || *recorded != "" { //nolint:staticcheck // nil ctx is accepted on purpose
		t.Fatalf("consistent store: err %v, recorded %q", err, *recorded)
	}
}
