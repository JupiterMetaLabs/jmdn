//go:build applygate

// Apply-gate tests for consensus.contract_value_rules_height: a contract that
// destroys itself with itself as beneficiary (SELFDESTRUCT, pre-Cancun) removes
// its balance from circulation without crediting anyone.
//
//	APPLYGATE_PG_DSN="host=127.0.0.1 user=postgres sslmode=disable" \
//	CGO_ENABLED=1 go test -tags applygate ./messaging/BlockProcessing/ -run TestContractValueRules -v

package BlockProcessing_test

import (
	"context"
	"errors"
	"math/big"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"gossipnode/DB_OPs"
	"gossipnode/config"
	"gossipnode/config/settings"
	"gossipnode/execbridge"
	"gossipnode/messaging/BlockProcessing"
	"gossipnode/metrics"
)

func setValueRulesHeight(t *testing.T, h uint64) {
	t.Helper()
	cfg := settings.Get()
	old := cfg.Consensus.ContractValueRulesHeight
	cfg.Consensus.ContractValueRulesHeight = h
	t.Cleanup(func() { cfg.Consensus.ContractValueRulesHeight = old })
}

// selfDestructInit is init code that destroys the contract being created with
// itself as beneficiary: ADDRESS; SELFDESTRUCT.
var selfDestructInit = []byte{0x30, 0xff}

// Block 1 deploys Forward and a Bomb holding 7 wei. Block 2 pays acctB through
// Forward (a contract tx that succeeds and commits) and then has the Bomb
// destroy itself with itself as beneficiary.
func valueRulesBlocks(t *testing.T) (bomb common.Address, blocks [][]config.Transaction) {
	t.Helper()
	fwd := contractAddr(acctA, 0)
	bomb = contractAddr(acctA, 1)
	return bomb, [][]config.Transaction{
		{deployTx(acctA, 0, mustHex(t, binForward)), deployValueTx(acctA, 1, mustHex(t, binBomb), big.NewInt(7))},
		{
			callTx(acctA, fwd, 2, calldata("pay(address)", acctB.Bytes()), big.NewInt(10)),
			callTx(acctA, bomb, 3, calldata("boom(address)", bomb.Bytes()), big.NewInt(0)),
		},
	}
}

// Below the height: the sequencer refuses to propose the block and names the
// SELFDESTRUCT tx. A block built without that check (an older sequencer) fails
// at apply after the first contract tx committed, and block apply halts.
func TestContractValueRules_SelfBeneficiaryBelowHeight(t *testing.T) {
	setRevertHeight(t, 0)
	setValueRulesHeight(t, 0)
	cleanup := buildHandle(t, t.TempDir())
	defer cleanup()
	seedGenesis(t)

	_, blocks := valueRulesBlocks(t)
	// The Bomb deployment reads acctA's nonce and balance, which the Forward
	// deployment writes: the sequencer holds it back for a later block. Build
	// block 1 the way a sequencer without the hold-back would, to reach the
	// state block 2 needs.
	b1 := legacySequencerBlock(t, 1, common.Hash{}, blocks[0], 1)
	if err := BlockProcessing.ProcessBlockTransactions(context.Background(), b1, nil); err != nil {
		t.Fatalf("block 1: %v", err)
	}

	probe := &config.ZKBlock{BlockNumber: 2, CoinbaseAddr: b1.CoinbaseAddr, ZKVMAddr: b1.ZKVMAddr, Transactions: blocks[1]}
	_, err := BlockProcessing.PredictContractCreatedAccounts(context.Background(), probe)
	var refused *BlockProcessing.RefusedTxsError
	if !errors.As(err, &refused) || len(refused.Txs) != 1 || refused.Txs[0].Hash != blocks[1][1].Hash {
		t.Fatalf("sequencer must refuse the SELFDESTRUCT tx, got %v", err)
	}

	b2 := sequencerBlock(t, 2, b1.BlockHash, blocks[1], false)
	err = BlockProcessing.ProcessBlockTransactions(context.Background(), b2, nil)
	if !errors.Is(err, BlockProcessing.ErrApplyHalted) {
		t.Fatalf("below the height the block must fail and halt (the prior behaviour), got %v", err)
	}
	t.Logf("REPRODUCED below the height: %v", err)
}

// From the height: the block applies on a sequencer and an independent
// validator, the Bomb's 7 wei are gone, and both stores agree.
func TestContractValueRules_SelfBeneficiaryFromHeight(t *testing.T) {
	setRevertHeight(t, 0)
	setValueRulesHeight(t, 1)
	bomb, blocks := valueRulesBlocks(t)
	a, b, _ := runSequencerThenValidator(t, blocks, true, []common.Address{bomb, acctB})
	if a[bomb].balance != "0" || b[bomb].balance != "0" {
		t.Fatalf("bomb balance sequencer=%s validator=%s, want 0", a[bomb].balance, b[bomb].balance)
	}
	if a[acctB] != b[acctB] {
		t.Fatalf("acctB differs: sequencer=%+v validator=%+v", a[acctB], b[acctB])
	}
	if r, err := BlockProcessing.ApplyHaltReason(); err != nil || r != "" {
		t.Fatalf("apply halted (%q, %v)", r, err)
	}
}

// From the height, a deployment carrying 5 wei whose init code destroys the
// new contract with itself as beneficiary applies; the sender pays the 5 wei.
func TestContractValueRules_DeployBurnFromHeight(t *testing.T) {
	setRevertHeight(t, 0)
	setValueRulesHeight(t, 1)
	fwd := contractAddr(acctA, 0)
	burnt := contractAddr(acctA, 2)
	blocks := [][]config.Transaction{
		{deployTx(acctA, 0, mustHex(t, binForward))},
		{
			callTx(acctA, fwd, 1, calldata("pay(address)", acctB.Bytes()), big.NewInt(10)),
			deployValueTx(acctA, 2, selfDestructInit, big.NewInt(5)),
		},
	}
	a, b, _ := runSequencerThenValidator(t, blocks, true, []common.Address{burnt, acctA})
	if a[burnt].balance != b[burnt].balance || (a[burnt].exists && a[burnt].balance != "0") {
		t.Fatalf("destroyed contract: sequencer=%+v validator=%+v, want no balance", a[burnt], b[burnt])
	}
	if a[acctA] != b[acctA] {
		t.Fatalf("sender differs: sequencer=%+v validator=%+v", a[acctA], b[acctA])
	}
}

// From the height, a contract tx whose value settlement fails for any other
// reason is applied as a status-0 revert rather than failing the block. A
// sender that cannot pay its value plus gas is such a case: the fold refuses
// it (insolvent), the tx reverts, and the gas fee is what it pays.
func TestContractValueRules_FoldFailureRevertsTx(t *testing.T) {
	setRevertHeight(t, 0)
	setValueRulesHeight(t, 1)
	cleanup := buildHandle(t, t.TempDir())
	defer cleanup()
	seedGenesis(t)

	fwd := contractAddr(acctA, 0)
	b1 := sequencerBlock(t, 1, common.Hash{}, []config.Transaction{deployTx(acctA, 0, mustHex(t, binForward))}, true)
	if err := BlockProcessing.ProcessBlockTransactions(context.Background(), b1, nil); err != nil {
		t.Fatalf("block 1: %v", err)
	}
	// Exactly the sender's balance as value: value + gas exceeds the balance at
	// the fold (the EVM runs at gas price 0, so execution itself succeeds).
	before := view(t, acctA)
	all, ok := new(big.Int).SetString(before.balance, 10)
	if !ok {
		t.Fatalf("bad balance %q", before.balance)
	}
	b2 := sequencerBlock(t, 2, b1.BlockHash, []config.Transaction{
		callTx(acctA, fwd, 1, calldata("pay(address)", acctB.Bytes()), all),
	}, true)
	insolventBefore := foldReverts(metrics.ContractFoldRevertInsolvent)
	if err := BlockProcessing.ProcessBlockTransactions(context.Background(), b2, nil); err != nil {
		t.Fatalf("from the height the block must apply, got %v", err)
	}
	if got := foldReverts(metrics.ContractFoldRevertInsolvent) - insolventBefore; got != 1 {
		t.Fatalf("jmdn_contract_fold_reverts_total{reason=insolvent} rose by %v, want 1", got)
	}
	after := view(t, acctA)
	if after.txNonce != 2 {
		t.Fatalf("sender nonce %d, want 2 (reverted tx still bumps it)", after.txNonce)
	}
	if after.balance == "0" || after.balance == before.balance {
		t.Fatalf("sender balance %s: want the gas fee charged, the value kept", after.balance)
	}
}

// armableDeployCode deploys a contract that, called with no data, sets slot 0
// ("arm"), and called with any data destroys itself with itself as
// beneficiary only when slot 0 is set ("trigger"). See predict_sameblock_test.go.
func armableDeployCode() []byte {
	runtime := common.FromHex("0x36600957" + "60015f5500" + "5b5f54601057" + "00" + "5b30ff")
	code := append([]byte{0x7f}, common.LeftPadBytes(runtime, 32)...)
	return append(code, 0x5f, 0x52, 0x60, byte(len(runtime)), 0x60, byte(32-len(runtime)), 0xf3)
}

// The review's same-block case on a real store: block 2 = [arm(), trigger()].
// Below the height the sequencer holds trigger() back for a later block (it
// depends on arm()); from the height the block applies on sequencer and
// validator and the contract's 7 wei leave circulation.
func TestContractValueRules_ArmThenTrigger(t *testing.T) {
	setRevertHeight(t, 0)
	armable := contractAddr(acctA, 0)
	blocks := [][]config.Transaction{
		{deployValueTx(acctA, 0, armableDeployCode(), big.NewInt(7))},
		{
			callTx(acctA, armable, 1, nil, big.NewInt(0)),
			callTx(acctB, armable, 0, []byte{1}, big.NewInt(0)),
		},
	}

	t.Run("below height: trigger held back", func(t *testing.T) {
		setValueRulesHeight(t, 0)
		cleanup := buildHandle(t, t.TempDir())
		defer cleanup()
		seedGenesis(t)
		b1 := sequencerBlock(t, 1, common.Hash{}, blocks[0], true)
		if err := BlockProcessing.ProcessBlockTransactions(context.Background(), b1, nil); err != nil {
			t.Fatalf("block 1: %v", err)
		}
		probe := &config.ZKBlock{BlockNumber: 2, CoinbaseAddr: b1.CoinbaseAddr, ZKVMAddr: b1.ZKVMAddr, Transactions: blocks[1]}
		_, err := BlockProcessing.PredictContractCreatedAccounts(context.Background(), probe)
		var refused *BlockProcessing.RefusedTxsError
		if !errors.As(err, &refused) || len(refused.Txs) != 1 || refused.Txs[0].Hash != blocks[1][1].Hash || !refused.Txs[0].Retry {
			t.Fatalf("trigger() must be held back for a later block, got %v", err)
		}
	})

	t.Run("from height: applies and burns", func(t *testing.T) {
		setValueRulesHeight(t, 1)
		a, b, _ := runSequencerThenValidator(t, blocks, true, []common.Address{armable})
		if a[armable].balance != "0" || b[armable].balance != "0" {
			t.Fatalf("armable balance sequencer=%s validator=%s, want 0", a[armable].balance, b[armable].balance)
		}
	})
}

func foldReverts(reason string) float64 {
	return testutil.ToFloat64(metrics.ContractFoldRevertsTotal.WithLabelValues(reason))
}

// mintingExecutor wraps the registered executor and, for one transaction,
// reports a value recipient 1 wei richer than the EVM left it: an execution
// that creates value, the accounting defect the fold's conservation check
// exists for.
type mintingExecutor struct {
	execbridge.ContractExecutor
	tx common.Hash
	to common.Address
}

func (m mintingExecutor) ExecuteTx(ctx context.Context, tx *config.Transaction, bctx execbridge.BlockExecContext) (*execbridge.ExecResult, error) {
	res, err := m.ContractExecutor.ExecuteTx(ctx, tx, bctx)
	if err == nil && res != nil && res.Success && tx.Hash == m.tx {
		if v := res.BalanceChanges[m.to]; v != nil {
			res.BalanceChanges[m.to] = new(big.Int).Add(v, big.NewInt(1))
		}
	}
	return res, err
}

// A contract tx whose execution creates value. Below the height it fails its
// block, as before. From the height it is applied as a revert (unchanged
// rule), and the revert is counted as value_not_conserved, not insolvent.
func TestContractValueRules_NonConservingFoldReverts(t *testing.T) {
	setRevertHeight(t, 0)
	fwd := contractAddr(acctA, 0)
	dst := freshAddr("non-conserving-fold")
	pay := callTx(acctA, fwd, 1, calldata("pay(address)", dst.Bytes()), big.NewInt(10))

	run := func(t *testing.T, height uint64) (sender, recipient acctView, err error) {
		setValueRulesHeight(t, height)
		cleanup := buildHandle(t, t.TempDir())
		defer cleanup()
		seedGenesis(t)
		b1 := sequencerBlock(t, 1, common.Hash{}, []config.Transaction{deployTx(acctA, 0, mustHex(t, binForward))}, true)
		if err := BlockProcessing.ProcessBlockTransactions(context.Background(), b1, nil); err != nil {
			t.Fatalf("block 1: %v", err)
		}
		inner := execbridge.Get()
		execbridge.SetExecutor(mintingExecutor{ContractExecutor: inner, tx: pay.Hash, to: dst})
		defer execbridge.SetExecutor(inner)
		b2 := sequencerBlock(t, 2, b1.BlockHash, []config.Transaction{pay}, true)
		err = BlockProcessing.ProcessBlockTransactions(context.Background(), b2, nil)
		return view(t, acctA), view(t, dst), err
	}

	t.Run("below the height the block fails", func(t *testing.T) {
		before := foldReverts(metrics.ContractFoldRevertValueNotConserved)
		_, _, err := run(t, 0)
		if err == nil || !errors.Is(err, config.ErrValueNotConserved) {
			t.Fatalf("below the height the block must fail on the fold, got %v", err)
		}
		if got := foldReverts(metrics.ContractFoldRevertValueNotConserved) - before; got != 0 {
			t.Fatalf("below the height nothing reverts, counter rose by %v", got)
		}
	})

	t.Run("from the height the tx reverts", func(t *testing.T) {
		nc := foldReverts(metrics.ContractFoldRevertValueNotConserved)
		ins := foldReverts(metrics.ContractFoldRevertInsolvent)
		sender, recipient, err := run(t, 1)
		if err != nil {
			t.Fatalf("from the height the block must apply, got %v", err)
		}
		if sender.txNonce != 2 {
			t.Fatalf("sender nonce %d, want 2 (the reverted tx still bumps it)", sender.txNonce)
		}
		if recipient.exists && recipient.balance != "0" {
			t.Fatalf("recipient balance %s: a reverted tx moves no value", recipient.balance)
		}
		if got := foldReverts(metrics.ContractFoldRevertValueNotConserved) - nc; got != 1 {
			t.Fatalf("counter{reason=value_not_conserved} rose by %v, want 1", got)
		}
		if got := foldReverts(metrics.ContractFoldRevertInsolvent) - ins; got != 0 {
			t.Fatalf("counter{reason=insolvent} rose by %v, want 0", got)
		}
	})
}

// The review repro: one block deploys a Bomb carrying 7 wei and then calls it
// to destroy itself with itself as beneficiary.
//
// Below the height an honest sequencer no longer proposes the call: it calls
// code created earlier in the block, so prediction holds it back for a later
// block (Retry). But a block that does carry both txs (a sequencer without
// the hold-back) still fails on the fold after the deployment committed
// contract state, and block apply halts on every node. Only the height closes
// that on the apply side.
func TestContractValueRules_SameBlockDeployCallBelowHeight(t *testing.T) {
	setRevertHeight(t, 0)
	setValueRulesHeight(t, 0)
	cleanup := buildHandle(t, t.TempDir())
	defer cleanup()
	seedGenesis(t)

	bomb := contractAddr(acctA, 0)
	txs := []config.Transaction{
		deployValueTx(acctA, 0, mustHex(t, binBomb), big.NewInt(7)),
		callTx(acctA, bomb, 1, calldata("boom(address)", bomb.Bytes()), big.NewInt(0)),
	}
	probe := &config.ZKBlock{BlockNumber: 1, CoinbaseAddr: &acctA, ZKVMAddr: &acctB, Transactions: txs}
	_, err := BlockProcessing.PredictContractCreatedAccounts(context.Background(), probe)
	var refused *BlockProcessing.RefusedTxsError
	if !errors.As(err, &refused) || len(refused.Txs) != 1 || refused.Txs[0].Hash != txs[1].Hash || !refused.Txs[0].Retry {
		t.Fatalf("the call to code created earlier in the block must be held back (Retry), got %v", err)
	}
	// The block such a sequencer would propose: both txs, stamped with the
	// accounts the deployment creates (predicted from the deployment alone).
	created, err := BlockProcessing.PredictContractCreatedAccounts(context.Background(),
		&config.ZKBlock{BlockNumber: 1, CoinbaseAddr: &acctA, ZKVMAddr: &acctB, Transactions: txs[:1]})
	if err != nil {
		t.Fatalf("predict the deployment: %v", err)
	}
	b1 := sequencerBlock(t, 1, common.Hash{}, txs, false)
	if err := DB_OPs.EnrichBlockAccountNoncesWithPredicted(b1, created); err != nil {
		t.Fatalf("stamp block 1: %v", err)
	}
	err = BlockProcessing.ProcessBlockTransactions(context.Background(), b1, nil)
	if !errors.Is(err, BlockProcessing.ErrApplyHalted) {
		t.Fatalf("below the height a block carrying both txs must halt apply, got %v", err)
	}
	if r, rerr := BlockProcessing.ApplyHaltReason(); rerr != nil || !strings.Contains(r, "native value not conserved") {
		t.Fatalf("halt reason %q (%v), want the native-value fold failure", r, rerr)
	}
}

// The same block with the height active applies on a sequencer and an
// independent validator: the Bomb's 7 wei are gone and both stores agree.
func TestContractValueRules_SameBlockDeployCallFromHeight(t *testing.T) {
	setRevertHeight(t, 0)
	setValueRulesHeight(t, 1)
	bomb := contractAddr(acctA, 0)
	txs := []config.Transaction{
		deployValueTx(acctA, 0, mustHex(t, binBomb), big.NewInt(7)),
		callTx(acctA, bomb, 1, calldata("boom(address)", bomb.Bytes()), big.NewInt(0)),
	}
	a, b, _ := runSequencerThenValidator(t, [][]config.Transaction{txs}, true, []common.Address{bomb, acctA})
	if a[bomb] != b[bomb] || a[acctA] != b[acctA] {
		t.Fatalf("stores differ: bomb %+v / %+v, sender %+v / %+v", a[bomb], b[bomb], a[acctA], b[acctA])
	}
	if a[bomb].exists && a[bomb].balance != "0" {
		t.Fatalf("bomb balance %s, want 0", a[bomb].balance)
	}
	if a[acctA].txNonce != 2 {
		t.Fatalf("sender nonce %d, want 2", a[acctA].txNonce)
	}
	if r, err := BlockProcessing.ApplyHaltReason(); err != nil || r != "" {
		t.Fatalf("apply halted (%q, %v)", r, err)
	}
}
