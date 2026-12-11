package evmexec

import (
	"context"
	"math/big"
	"os"
	"testing"

	"github.com/JupiterMetaLabs/ThebeDB/pkg/kv"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"gossipnode/DB_OPs/contractDB"
	"gossipnode/config"
	"gossipnode/config/settings"
	"gossipnode/execbridge"
	"gossipnode/internal/txrules"
)

// TestMain loads settings (the executor reads the gas-rules height) and removes
// the key material settings.Load writes into ./config.
func TestMain(m *testing.M) {
	if _, err := settings.Load(); err != nil {
		panic("evmexec tests: load settings: " + err.Error())
	}
	code := m.Run()
	_ = os.Remove("config/bls.json")
	_ = os.Remove("config/peer.json")
	_ = os.Remove("config")
	os.Exit(code)
}

// ledger is a map-backed AccountReader: the executor's committed balances.
type ledger map[common.Address]*big.Int

func (l ledger) AccountState(a common.Address) (*big.Int, uint64, error) {
	if b, ok := l[a]; ok {
		return new(big.Int).Set(b), 0, nil
	}
	return new(big.Int), 0, nil
}

const testChainID = 8000800

var (
	sender = common.HexToAddress("0x00000000000000000000000000000000000a11ce")
	other  = common.HexToAddress("0x000000000000000000000000000000000000be11")
)

func newTestExecutor(t *testing.T, l ledger) *Executor {
	t.Helper()
	store, err := kv.NewStore(kv.Config{Backend: kv.BackendBadger, Path: t.TempDir()})
	if err != nil {
		t.Fatalf("badger: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	repo := contractDB.NewKVStateRepository(store, nil)
	return New(testChainID,
		func() (*contractDB.ContractDB, error) { return contractDB.NewContractDBWithAccountSource(l, repo), nil },
		func(common.Address) bool { return true })
}

func bctx(n uint64) execbridge.BlockExecContext {
	return execbridge.BlockExecContext{ChainID: testChainID, BlockNumber: n, BlockHash: common.HexToHash("0xb1"), Time: 1_700_000_000, GasLimit: 30_000_000}
}

func deploy(nonce uint64, code []byte, value int64, gas uint64) *config.Transaction {
	from := sender
	return &config.Transaction{
		Hash: crypto.Keccak256Hash([]byte{byte(nonce)}, code), From: &from, Nonce: nonce,
		Value: big.NewInt(value), GasLimit: gas, GasPrice: big.NewInt(1_000_000_000),
		ChainID: big.NewInt(testChainID), Data: code,
	}
}

func call(nonce uint64, to common.Address, value int64) *config.Transaction {
	from := sender
	return &config.Transaction{
		Hash: crypto.Keccak256Hash([]byte{0xca, byte(nonce)}), From: &from, To: &to, Nonce: nonce,
		Value: big.NewInt(value), GasLimit: 200_000, GasPrice: big.NewInt(1_000_000_000),
		ChainID: big.NewInt(testChainID),
	}
}

// selfDestructSelf is ADDRESS; SELFDESTRUCT.
var selfDestructSelf = []byte{0x30, 0xff}

// selfDestructTo is PUSH20 <to>; SELFDESTRUCT.
func selfDestructTo(to common.Address) []byte {
	return append(append([]byte{0x73}, to.Bytes()...), 0xff)
}

// returnRuntime wraps runtime (≤ 32 bytes) in init code that deploys it.
func returnRuntime(runtime []byte) []byte {
	word := common.LeftPadBytes(runtime, 32)
	code := append([]byte{0x7f}, word...)                  // PUSH32 word
	code = append(code, 0x5f, 0x52)                        // PUSH0 MSTORE
	code = append(code, 0x60, byte(len(runtime)))          // PUSH1 len
	code = append(code, 0x60, byte(32-len(runtime)), 0xf3) // PUSH1 offset RETURN
	return code
}

func valueSum(pre ledger, abs map[common.Address]*big.Int) *big.Int {
	s := new(big.Int)
	for a, v := range abs {
		p := pre[a]
		if p == nil {
			p = new(big.Int)
		}
		s.Add(s, new(big.Int).Sub(v, p))
	}
	return s
}

// Deployment with 5 wei whose init code destroys the new contract with itself
// as beneficiary: the 5 wei leave circulation, and the result says so.
func TestExecuteTx_DeploySelfBeneficiaryReportsBurn(t *testing.T) {
	l := ledger{sender: big.NewInt(1_000)}
	ex := newTestExecutor(t, l)
	res, err := ex.ExecuteTx(context.Background(), deploy(0, selfDestructSelf, 5, 200_000), bctx(10))
	if err != nil || !res.Success {
		t.Fatalf("exec: err=%v success=%v (%v)", err, res.Success, res.Err)
	}
	if res.SelfBurns != 1 || res.BurnedValue == nil || res.BurnedValue.Int64() != 5 {
		t.Fatalf("SelfBurns=%d BurnedValue=%v, want 1 / 5", res.SelfBurns, res.BurnedValue)
	}
	if s := valueSum(l, res.BalanceChanges); s.Int64() != -5 {
		t.Fatalf("value deltas sum to %s, want -5", s)
	}
	if _, ferr := config.FoldContractExecution(l, res.BalanceChanges, sender, other, other, big.NewInt(0), nil); ferr == nil {
		t.Fatal("the fold without the burn must refuse (the reported failure)")
	}
	if _, ferr := config.FoldContractExecutionWithBurn(l, res.BalanceChanges, res.BurnedValue, sender, other, other, big.NewInt(0), nil); ferr != nil {
		t.Fatalf("the fold with the recorded burn must settle: %v", ferr)
	}
}

// The same with another beneficiary is a value move, not a burn.
func TestExecuteTx_DeployOtherBeneficiaryNoBurn(t *testing.T) {
	l := ledger{sender: big.NewInt(1_000)}
	ex := newTestExecutor(t, l)
	res, err := ex.ExecuteTx(context.Background(), deploy(0, selfDestructTo(other), 5, 200_000), bctx(10))
	if err != nil || !res.Success {
		t.Fatalf("exec: err=%v success=%v (%v)", err, res.Success, res.Err)
	}
	if res.SelfBurns != 0 || res.BurnedValue != nil {
		t.Fatalf("SelfBurns=%d BurnedValue=%v, want 0 / nil", res.SelfBurns, res.BurnedValue)
	}
	if s := valueSum(l, res.BalanceChanges); s.Sign() != 0 {
		t.Fatalf("value deltas sum to %s, want 0", s)
	}
	if got := res.BalanceChanges[other]; got == nil || got.Int64() != 5 {
		t.Fatalf("beneficiary balance %v, want 5", got)
	}
}

// A call to a funded contract that destroys itself with itself as beneficiary
// burns its whole balance, even though the call sends no value.
func TestExecuteTx_CallSelfBeneficiaryBurnsBalance(t *testing.T) {
	l := ledger{sender: big.NewInt(1_000)}
	ex := newTestExecutor(t, l)
	dep, err := ex.ExecuteTx(context.Background(), deploy(0, returnRuntime(selfDestructSelf), 0, 200_000), bctx(10))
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
	if res.SelfBurns != 1 || res.BurnedValue.Int64() != 7 {
		t.Fatalf("SelfBurns=%d BurnedValue=%v, want 1 / 7", res.SelfBurns, res.BurnedValue)
	}
	if s := valueSum(l, res.BalanceChanges); s.Int64() != -7 {
		t.Fatalf("value deltas sum to %s, want -7", s)
	}
}

func setGasRulesHeight(t *testing.T, h uint64) {
	t.Helper()
	cfg := settings.Get()
	old := cfg.Consensus.TxGasRulesHeight
	cfg.Consensus.TxGasRulesHeight = h
	t.Cleanup(func() { cfg.Consensus.TxGasRulesHeight = old })
}

// From the gas-rules height the EVM gets the gas left after the intrinsic
// gas, and the reported gas used never exceeds the limit.
func TestExecuteTx_GasRulesChargeIntrinsicFirst(t *testing.T) {
	l := ledger{sender: big.NewInt(1_000)}
	code := returnRuntime(selfDestructSelf)

	setGasRulesHeight(t, 0)
	before, err := newTestExecutor(t, l).ExecuteTx(context.Background(), deploy(0, code, 0, 200_000), bctx(10))
	if err != nil || !before.Success {
		t.Fatalf("before: %v %v", err, before.Err)
	}

	setGasRulesHeight(t, 10)
	after, err := newTestExecutor(t, l).ExecuteTx(context.Background(), deploy(0, code, 0, 200_000), bctx(10))
	if err != nil || !after.Success {
		t.Fatalf("after: %v %v", err, after.Err)
	}
	if after.GasUsed != before.GasUsed || after.GasUsed > 200_000 {
		t.Fatalf("gas used before=%d after=%d (limit 200000)", before.GasUsed, after.GasUsed)
	}

	// A limit below the intrinsic gas (53000 + data) is a status-0 revert
	// charged the full limit, from the height only.
	low, err := newTestExecutor(t, l).ExecuteTx(context.Background(), deploy(0, code, 0, 53_000), bctx(10))
	if err != nil || low.Success || low.GasUsed != 53_000 {
		t.Fatalf("low limit: err=%v success=%v gasUsed=%d", err, low.Success, low.GasUsed)
	}

	// With the intrinsic gas plus 50, the EVM used to get the whole limit and
	// succeed; from the height it gets 50 and runs out of gas.
	ig, err := txrules.IntrinsicGas(deploy(0, code, 0, 0))
	if err != nil {
		t.Fatalf("intrinsic: %v", err)
	}
	tight := deploy(0, code, 0, ig+50)
	setGasRulesHeight(t, 0)
	if r, _ := newTestExecutor(t, l).ExecuteTx(context.Background(), tight, bctx(10)); !r.Success {
		t.Fatalf("below the height the tight limit should succeed: %v", r.Err)
	}
	setGasRulesHeight(t, 10)
	if r, _ := newTestExecutor(t, l).ExecuteTx(context.Background(), tight, bctx(10)); r.Success || r.GasUsed > ig+50 {
		t.Fatalf("from the height the tight limit should run out of gas: success=%v gasUsed=%d", r.Success, r.GasUsed)
	}
}

// The execbridge state-key kinds are the ContractDB ones by value.
func TestStateKeyKindsMatch(t *testing.T) {
	pairs := [][2]uint8{
		{uint8(contractDB.StateBalance), uint8(execbridge.StateBalance)},
		{uint8(contractDB.StateNonce), uint8(execbridge.StateNonce)},
		{uint8(contractDB.StateCode), uint8(execbridge.StateCode)},
		{uint8(contractDB.StateSlot), uint8(execbridge.StateSlot)},
		{uint8(contractDB.StateExistence), uint8(execbridge.StateExistence)},
	}
	for _, p := range pairs {
		if p[0] != p[1] {
			t.Fatalf("kind mismatch %v", pairs)
		}
	}
}

// From the gas-rules height the access list paid for in the intrinsic gas is
// honoured: a slot in it is warm, so an SLOAD costs 100, not 2100. The limit
// here covers the intrinsic gas and a warm SLOAD only, as it would on
// Ethereum; without pre-warming the call runs out of gas.
func TestExecuteTx_GasRulesWarmAccessList(t *testing.T) {
	l := ledger{sender: big.NewInt(1_000_000_000_000_000_000)}
	ex := newTestExecutor(t, l)
	slot := common.HexToHash("0x05")
	// PUSH1 0x05 SLOAD POP STOP
	dep, err := ex.ExecuteTx(context.Background(), deploy(0, returnRuntime([]byte{0x60, 0x05, 0x54, 0x50, 0x00}), 0, 200_000), bctx(10))
	if err != nil || !dep.Success {
		t.Fatalf("deploy: %v %v", err, dep.Err)
	}
	if _, err := dep.CommitState(); err != nil {
		t.Fatalf("commit: %v", err)
	}
	c := dep.ContractAddress

	tx := call(1, c, 0)
	tx.Type = 1
	tx.AccessList = config.AccessList{{Address: c, StorageKeys: []common.Hash{slot}}}
	ig, err := txrules.IntrinsicGas(tx)
	if err != nil || ig != 21000+2400+1900 {
		t.Fatalf("intrinsic %d %v", ig, err)
	}
	tx.GasLimit = ig + 150 // PUSH1 3 + warm SLOAD 100 + POP 2 = 105

	setGasRulesHeight(t, 10)
	res, err := ex.ExecuteTx(context.Background(), tx, bctx(11))
	if err != nil || !res.Success {
		t.Fatalf("with the access list honoured the call must succeed: err=%v success=%v (%v)", err, res.Success, res.Err)
	}
	if res.GasUsed != ig+105 {
		t.Fatalf("gas used %d, want intrinsic %d + 105", res.GasUsed, ig)
	}

	// The same call with the slot left out of the access list pays the cold
	// SLOAD and runs out of gas within the same limit.
	cold := call(2, c, 0)
	cold.Type = 1
	cold.AccessList = config.AccessList{{Address: c}}
	cig, _ := txrules.IntrinsicGas(cold)
	cold.GasLimit = cig + 150
	if r, _ := ex.ExecuteTx(context.Background(), cold, bctx(11)); r.Success {
		t.Fatal("a cold SLOAD must not fit in 150 gas")
	}
}
