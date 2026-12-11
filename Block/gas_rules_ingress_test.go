package Block

import (
	"errors"
	"math/big"
	"os"
	"testing"

	"gossipnode/config"
	"gossipnode/config/settings"

	"github.com/ethereum/go-ethereum/common"
)

// checkTxGasRulesAtIngress reads no tip while tx_gas_rules_height is unset,
// takes the in-memory tip when it is known (no store read per submission),
// falls back to the store only when it is not, and applies the price floor
// from the block at the height.
func TestCheckTxGasRulesAtIngress_Tip(t *testing.T) {
	if !settings.IsLoaded() {
		if _, err := settings.Load(); err != nil {
			t.Fatalf("settings: %v", err)
		}
		t.Cleanup(func() {
			_ = os.Remove("config/bls.json")
			_ = os.Remove("config/peer.json")
			_ = os.Remove("config")
		})
	}
	cfg := settings.Get()
	oldHeight := cfg.Consensus.TxGasRulesHeight
	oldCached, oldStored := cachedTipFn, storedTipFn
	t.Cleanup(func() {
		cfg.Consensus.TxGasRulesHeight = oldHeight
		cachedTipFn, storedTipFn = oldCached, oldStored
	})

	var cachedReads, storedReads int
	var cached, stored uint64
	var cachedKnown bool
	var storedErr error
	cachedTipFn = func() (uint64, bool) { cachedReads++; return cached, cachedKnown }
	storedTipFn = func() (uint64, error) { storedReads++; return stored, storedErr }

	from, to := common.HexToAddress("0xa11ce"), common.HexToAddress("0xb0b")
	free := &config.Transaction{From: &from, To: &to, Value: big.NewInt(1), GasLimit: 21000, GasPrice: big.NewInt(0)}

	check := func(name string, wantRefused bool, wantCached, wantStored int) {
		t.Helper()
		cachedReads, storedReads = 0, 0
		err := checkTxGasRulesAtIngress(free)
		if (err != nil) != wantRefused {
			t.Fatalf("%s: refused=%v (%v), want refused=%v", name, err != nil, err, wantRefused)
		}
		if cachedReads != wantCached || storedReads != wantStored {
			t.Fatalf("%s: tip reads cached=%d stored=%d, want %d/%d", name, cachedReads, storedReads, wantCached, wantStored)
		}
	}

	cfg.Consensus.TxGasRulesHeight = 0
	cachedKnown, cached = true, 1_000
	check("height unset", false, 0, 0)

	cfg.Consensus.TxGasRulesHeight = 100
	cached = 98
	check("cached tip, next block below the height", false, 1, 0)
	cached = 99
	check("cached tip, next block at the height", true, 1, 0)

	cachedKnown, cached = false, 0
	stored = 98
	check("no cached tip, stored tip below", false, 1, 1)
	stored = 99
	check("no cached tip, stored tip at", true, 1, 1)
	storedErr = errors.New("store unavailable")
	check("no tip readable: admission does not refuse", false, 1, 1)
}
