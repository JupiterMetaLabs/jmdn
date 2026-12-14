package BlockProcessing

import (
	"context"
	"errors"
	"math/big"
	"testing"

	"github.com/JupiterMetaLabs/ThebeDB/pkg/kv"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"gossipnode/DB_OPs/contractDB"
	"gossipnode/SmartContract/evmexec"
	"gossipnode/config"
	"gossipnode/execbridge"
)

// armableRuntime: called with no data it sets slot 0 to 1 ("arm"); called with
// any data it destroys the contract with itself as beneficiary, but only when
// slot 0 is set ("trigger").
//
//	CALLDATASIZE PUSH1 0x09 JUMPI  PUSH1 1 PUSH0 SSTORE STOP
//	0x09: JUMPDEST PUSH0 SLOAD PUSH1 0x10 JUMPI STOP
//	0x10: JUMPDEST ADDRESS SELFDESTRUCT
var armableRuntime = common.FromHex("0x36600957" + "60015f5500" + "5b5f54601057" + "00" + "5b30ff")

type ledgerMap map[common.Address]*big.Int

func (l ledgerMap) AccountState(a common.Address) (*big.Int, uint64, error) {
	if b, ok := l[a]; ok {
		return new(big.Int).Set(b), 0, nil
	}
	return new(big.Int), 0, nil
}

// initFor wraps a runtime of at most 32 bytes in deploying init code.
func initFor(runtime []byte) []byte {
	code := append([]byte{0x7f}, common.LeftPadBytes(runtime, 32)...)
	code = append(code, 0x5f, 0x52, 0x60, byte(len(runtime)), 0x60, byte(32-len(runtime)), 0xf3)
	return code
}

type sameBlockEnv struct {
	ex       *evmexec.Executor
	ledger   ledgerMap
	code     map[common.Address]bool
	sender   common.Address
	other    common.Address
	contract common.Address
}

func newSameBlockEnv(t *testing.T) *sameBlockEnv {
	t.Helper()
	loadSettingsOnce(t)
	store, err := kv.NewStore(kv.Config{Backend: kv.BackendBadger, Path: t.TempDir()})
	if err != nil {
		t.Fatalf("badger: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	repo := contractDB.NewKVStateRepository(store, nil)
	env := &sameBlockEnv{
		ledger: ledgerMap{},
		code:   map[common.Address]bool{},
		sender: common.HexToAddress("0x5e11de2"),
		other:  common.HexToAddress("0x07e5"),
	}
	env.ledger[env.sender] = big.NewInt(1_000_000_000_000_000_000)
	env.ledger[env.other] = big.NewInt(1_000_000_000_000_000_000)
	env.ex = evmexec.New(8000800,
		func() (*contractDB.ContractDB, error) {
			return contractDB.NewContractDBWithAccountSource(env.ledger, repo), nil
		},
		func(a common.Address) bool { return env.code[a] })
	execbridge.SetExecutor(env.ex)
	t.Cleanup(func() { execbridge.SetExecutor(nil) })

	dep, err := env.ex.ExecuteTx(context.Background(), env.tx(env.sender, 0, nil, initFor(armableRuntime), 0), contractExecContext(1, common.Hash{1}, 1_700_000_000, env.other, 0))
	if err != nil || !dep.Success {
		t.Fatalf("deploy: %v %v", err, dep.Err)
	}
	if _, err := dep.CommitState(); err != nil {
		t.Fatalf("commit: %v", err)
	}
	env.contract = dep.ContractAddress
	env.code[env.contract] = true
	env.ledger[env.contract] = big.NewInt(7)
	return env
}

func (e *sameBlockEnv) tx(from common.Address, nonce uint64, to *common.Address, data []byte, value int64) *config.Transaction {
	f := from
	return &config.Transaction{
		Hash: crypto.Keccak256Hash(from.Bytes(), []byte{byte(nonce)}, data), From: &f, To: to, Nonce: nonce,
		Value: big.NewInt(value), GasLimit: 500_000, GasPrice: big.NewInt(1_000_000_000),
		ChainID: big.NewInt(8000800), Data: data,
	}
}

func (e *sameBlockEnv) arm(nonce uint64) config.Transaction {
	return *e.tx(e.sender, nonce, &e.contract, nil, 0)
}

func (e *sameBlockEnv) trigger(nonce uint64) config.Transaction {
	return *e.tx(e.other, nonce, &e.contract, []byte{1}, 0)
}

func (e *sameBlockEnv) block(txs ...config.Transaction) *config.ZKBlock {
	cb := common.HexToAddress("0xc0ba5e")
	zk := common.HexToAddress("0x2c")
	return &config.ZKBlock{BlockNumber: 10, BlockHash: common.Hash{2}, Timestamp: 1_700_000_100, CoinbaseAddr: &cb, ZKVMAddr: &zk, Transactions: txs}
}

func refusedOf(t *testing.T, err error) map[common.Hash]RefusedTx {
	t.Helper()
	out := map[common.Hash]RefusedTx{}
	if err == nil {
		return out
	}
	var r *RefusedTxsError
	if !errors.As(err, &r) {
		t.Fatalf("unexpected error: %v", err)
	}
	for _, x := range r.Txs {
		out[x.Hash] = x
	}
	return out
}

// The review's case: arm() and trigger() in one block. On the pre-block state
// trigger() finds slot 0 unset and does nothing, so simulating it alone sees no
// burn; at apply, after arm(), it destroys the contract with itself as
// beneficiary. Below the height the sequencer must hold trigger() back.
func TestPredictSameBlock_ArmThenTriggerIsHeldBack(t *testing.T) {
	env := newSameBlockEnv(t)
	setContractValueRulesHeight(t, 0)
	arm, trig := env.arm(1), env.trigger(0)

	alone, err := env.ex.ExecuteTx(context.Background(), &trig, contractExecContext(10, common.Hash{2}, 1_700_000_100, common.Address{}, 1))
	if err != nil || alone.SelfBurns != 0 {
		t.Fatalf("pre-block simulation of trigger() should see no burn: %v %d", err, alone.SelfBurns)
	}

	_, err = PredictContractCreatedAccounts(context.Background(), env.block(arm, trig))
	got := refusedOf(t, err)
	if r, ok := got[trig.Hash]; !ok || !r.Retry {
		t.Fatalf("trigger() must be held back for a later block, got %+v", got)
	}
	if _, ok := got[arm.Hash]; ok {
		t.Fatalf("arm() must be proposed, got %+v", got)
	}
}

// Once arm() is committed, trigger() alone burns on the pre-block state too
// and is refused for good.
func TestPredictSameBlock_TriggerAfterArmIsRefused(t *testing.T) {
	env := newSameBlockEnv(t)
	setContractValueRulesHeight(t, 0)
	arm := env.arm(1)
	r, err := env.ex.ExecuteTx(context.Background(), &arm, contractExecContext(9, common.Hash{3}, 1_700_000_050, common.Address{}, 0))
	if err != nil || !r.Success {
		t.Fatalf("arm: %v %v", err, r.Err)
	}
	if _, err := r.CommitState(); err != nil {
		t.Fatalf("commit arm: %v", err)
	}
	trig := env.trigger(0)
	_, err = PredictContractCreatedAccounts(context.Background(), env.block(trig))
	got := refusedOf(t, err)
	if x, ok := got[trig.Hash]; !ok || x.Retry {
		t.Fatalf("trigger() after arm must be refused (not retried), got %+v", got)
	}
}

// A call to code deployed earlier in the same block is held back: on the
// pre-block state the address has no code, so its simulation would be wrong.
func TestPredictSameBlock_CallToNewCodeIsHeldBack(t *testing.T) {
	env := newSameBlockEnv(t)
	setContractValueRulesHeight(t, 0)
	deploy := *env.tx(env.sender, 1, nil, initFor(armableRuntime), 0)
	sim, err := env.ex.ExecuteTx(context.Background(), &deploy, contractExecContext(10, common.Hash{2}, 1_700_000_100, common.Address{}, 0))
	if err != nil || !sim.Success {
		t.Fatalf("simulate deploy: %v", err)
	}
	child := sim.ContractAddress
	if env.code[child] {
		t.Fatal("child must have no code before the block")
	}
	call := *env.tx(env.other, 0, &child, nil, 0)
	_, err = PredictContractCreatedAccounts(context.Background(), env.block(deploy, call))
	got := refusedOf(t, err)
	if x, ok := got[call.Hash]; !ok || !x.Retry {
		t.Fatalf("call to code created earlier in the block must be held back, got %+v", got)
	}
}

// Independent transactions are proposed together: a transfer between other
// accounts does not hold back a contract call that does not read them.
func TestPredictSameBlock_IndependentTxsProposed(t *testing.T) {
	env := newSameBlockEnv(t)
	setContractValueRulesHeight(t, 0)
	a, b := common.HexToAddress("0xaa"), common.HexToAddress("0xbb")
	env.ledger[a] = big.NewInt(1_000_000_000_000_000_000)
	transfer := *env.tx(a, 0, &b, nil, 5)
	trig := env.trigger(0) // not armed: reads slot 0, which nothing writes
	if _, err := PredictContractCreatedAccounts(context.Background(), env.block(transfer, trig)); err != nil {
		t.Fatalf("independent txs must be proposed, got %v", err)
	}
}

// From the height none of this applies: the fold settles the burn.
func TestPredictSameBlock_FromHeightNoHoldBack(t *testing.T) {
	env := newSameBlockEnv(t)
	setContractValueRulesHeight(t, 10)
	if _, err := PredictContractCreatedAccounts(context.Background(), env.block(env.arm(1), env.trigger(0))); err != nil {
		t.Fatalf("from the height the block must be proposed, got %v", err)
	}
}

// A held-back tx holds back every later tx from the same sender, whatever it
// reads: proposing nonce 2 would leave nonce 1 stale when it comes back.
func TestPredictSameBlock_HeldBackSenderHoldsLaterNonces(t *testing.T) {
	env := newSameBlockEnv(t)
	setContractValueRulesHeight(t, 0)
	b := common.HexToAddress("0xbb")
	transfer := *env.tx(env.sender, 1, &b, nil, 5)                    // writes the sender's balance and nonce
	deploy := *env.tx(env.sender, 2, nil, initFor(armableRuntime), 1) // value create: reads the sender's balance
	call := *env.tx(env.sender, 3, &env.contract, []byte{1}, 0)       // reads nothing the transfer writes
	_, err := PredictContractCreatedAccounts(context.Background(), env.block(transfer, deploy, call))
	got := refusedOf(t, err)
	if _, ok := got[transfer.Hash]; ok {
		t.Fatalf("nonce 1 must be proposed, got %+v", got)
	}
	for _, h := range []common.Hash{deploy.Hash, call.Hash} {
		if r, ok := got[h]; !ok || !r.Retry {
			t.Fatalf("later nonces must be held back with retry, got %+v", got)
		}
	}
}

// A deposit (value) to a contract does not hold back a later zero-value call
// to it that reads only unrelated storage: the call's existence check on the
// contract does not depend on its balance.
func TestPredictSameBlock_DepositThenCallProposed(t *testing.T) {
	env := newSameBlockEnv(t)
	setContractValueRulesHeight(t, 0)
	deposit := *env.tx(env.sender, 1, &env.contract, []byte{1}, 1) // trigger path, not armed: reads slot 0, keeps the value
	call := *env.tx(env.other, 0, &env.contract, []byte{1}, 0)
	if _, err := PredictContractCreatedAccounts(context.Background(), env.block(deposit, call)); err != nil {
		t.Fatalf("both must be proposed, got %v", err)
	}
}
