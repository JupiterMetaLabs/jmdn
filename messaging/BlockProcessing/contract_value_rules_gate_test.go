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
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"gossipnode/config"
	"gossipnode/config/settings"
	"gossipnode/messaging/BlockProcessing"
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
	b1 := sequencerBlock(t, 1, common.Hash{}, blocks[0], true)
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
	if err := BlockProcessing.ProcessBlockTransactions(context.Background(), b2, nil); err != nil {
		t.Fatalf("from the height the block must apply, got %v", err)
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
