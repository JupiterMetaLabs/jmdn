package evmexec

import (
	"context"
	"math"
	"math/big"
	"reflect"
	"testing"

	"github.com/ethereum/go-ethereum/params"

	"gossipnode/SmartContract/internal/evm"
	"gossipnode/internal/txrules"
)

// The chain config the apply-path executor runs with enables no fork from
// Cancun on, so the pre-Cancun SELFDESTRUCT order the self-burn accounting
// relies on holds.
func TestForkSet_ExecutionConfigIsPreCancun(t *testing.T) {
	ex := newTestExecutor(t, ledger{})
	cfg := ex.evm.ChainConfig
	if cfg.CancunTime != nil {
		t.Fatalf("CancunTime = %d, want nil", *cfg.CancunTime)
	}
	for name, v := range map[string]*uint64{
		"PragueTime": cfg.PragueTime, "OsakaTime": cfg.OsakaTime, "AmsterdamTime": cfg.AmsterdamTime,
		"BogotaTime": cfg.BogotaTime, "UBTTime": cfg.UBTTime,
	} {
		if v != nil {
			t.Fatalf("%s = %d, want nil", name, *v)
		}
	}
	if err := requirePreCancunForkSet(cfg, ex.evm.VMConfig); err != nil {
		t.Fatalf("execution config refused: %v", err)
	}
}

// The guard refuses Cancun, a later fork on its own, and EIP-6780 as an extra
// EIP, at any scheduled time.
func TestForkSet_GuardRefusesCancunAndLater(t *testing.T) {
	zero, later := uint64(0), uint64(4_000_000_000)
	for name, set := range map[string]func(*params.ChainConfig){
		"Cancun at genesis":   func(c *params.ChainConfig) { c.CancunTime = &zero },
		"Cancun scheduled":    func(c *params.ChainConfig) { c.CancunTime = &later },
		"Prague without it":   func(c *params.ChainConfig) { c.PragueTime = &zero },
		"Amsterdam scheduled": func(c *params.ChainConfig) { c.AmsterdamTime = &later },
	} {
		cfg := evm.NewChainConfig(testChainID)
		set(cfg)
		if err := requirePreCancunForkSet(cfg, evm.NewVMConfig()); err == nil {
			t.Fatalf("%s: guard accepted the config", name)
		}
	}
	vmCfg := evm.NewVMConfig()
	vmCfg.ExtraEips = append(vmCfg.ExtraEips, 6780)
	if err := requirePreCancunForkSet(evm.NewChainConfig(testChainID), vmCfg); err == nil {
		t.Fatal("guard accepted EIP-6780 as an extra EIP")
	}
}

// internal/txrules prices intrinsic gas with its own copy of the fork flags.
// It must equal what the execution config yields at every block and time, so
// a fork change in one place cannot leave the other behind.
func TestForkSet_TxrulesMatchesChainConfig(t *testing.T) {
	cfg := evm.NewChainConfig(testChainID)
	for _, at := range []struct {
		num  uint64
		time uint64
	}{{0, 0}, {1, 1_700_000_000}, {50_000_000, 4_000_000_000}, {math.MaxUint64, math.MaxUint64}} {
		got := cfg.Rules(new(big.Int).SetUint64(at.num), true, at.time)
		if want := txrules.ForkRules(); !reflect.DeepEqual(got, want) {
			t.Fatalf("block %d time %d: chain config rules\n%+v\ndiffer from txrules\n%+v", at.num, at.time, got, want)
		}
	}
}

// A SELFDESTRUCT of an EXISTING contract to another beneficiary (the case
// EIP-6780 orders differently) is a value move: no burn, value conserved, the
// beneficiary credited.
func TestExecuteTx_CallOtherBeneficiaryNoBurn(t *testing.T) {
	l := ledger{sender: big.NewInt(1_000)}
	ex := newTestExecutor(t, l)
	dep, err := ex.ExecuteTx(context.Background(), deploy(0, returnRuntime(selfDestructTo(other)), 0, 200_000), bctx(10))
	if err != nil || !dep.Success {
		t.Fatalf("deploy: err=%v success=%v (%v)", err, dep.Success, dep.Err)
	}
	if _, err := dep.CommitState(); err != nil {
		t.Fatalf("commit: %v", err)
	}
	c := dep.ContractAddress
	l[c] = big.NewInt(7)

	res, err := ex.ExecuteTx(context.Background(), call(1, c, 0), bctx(11))
	if err != nil || !res.Success {
		t.Fatalf("call: err=%v success=%v (%v)", err, res.Success, res.Err)
	}
	if res.SelfBurns != 0 || res.BurnedValue != nil {
		t.Fatalf("SelfBurns=%d BurnedValue=%v, want 0 / nil", res.SelfBurns, res.BurnedValue)
	}
	if s := valueSum(l, res.BalanceChanges); s.Sign() != 0 {
		t.Fatalf("value deltas sum to %s, want 0", s)
	}
	if got := res.BalanceChanges[other]; got == nil || got.Int64() != 7 {
		t.Fatalf("beneficiary balance %v, want 7", got)
	}
	if got := res.BalanceChanges[c]; got == nil || got.Sign() != 0 {
		t.Fatalf("destroyed contract balance %v, want 0", got)
	}
}
