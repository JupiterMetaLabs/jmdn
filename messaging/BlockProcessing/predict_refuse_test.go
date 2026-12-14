package BlockProcessing

import (
	"context"
	"errors"
	"math/big"
	"os"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"gossipnode/config"
	"gossipnode/config/settings"
	"gossipnode/execbridge"
)

// loadSettingsOnce loads settings for tests that read consensus heights, unless
// another test already did, and removes the key material Load writes.
func loadSettingsOnce(t *testing.T) {
	t.Helper()
	if settings.IsLoaded() {
		return
	}
	if _, err := settings.Load(); err != nil {
		t.Fatalf("load settings: %v", err)
	}
	t.Cleanup(func() {
		_ = os.Remove("config/bls.json")
		_ = os.Remove("config/peer.json")
		_ = os.Remove("config")
	})
}

// burnExecutor reports every tx as a successful contract execution; the ones
// listed in burns as running a self-beneficiary SELFDESTRUCT.
type burnExecutor struct{ burns map[common.Hash]int }

func (burnExecutor) IsContractTx(*config.Transaction) bool { return true }

func (b burnExecutor) ExecuteTx(_ context.Context, tx *config.Transaction, _ execbridge.BlockExecContext) (*execbridge.ExecResult, error) {
	r := &execbridge.ExecResult{Handled: true, Success: true}
	if n := b.burns[tx.Hash]; n > 0 {
		r.SelfBurns, r.BurnedValue = n, big.NewInt(0)
	}
	return r, nil
}

func setContractValueRulesHeight(t *testing.T, h uint64) {
	t.Helper()
	cfg := settings.Get()
	old := cfg.Consensus.ContractValueRulesHeight
	cfg.Consensus.ContractValueRulesHeight = h
	t.Cleanup(func() { cfg.Consensus.ContractValueRulesHeight = old })
}

// Below consensus.contract_value_rules_height the sequencer keeps a contract
// tx that destroys a contract with itself as beneficiary out of the proposal
// (whatever the amount), and names it; from the height it proposes it.
func TestPredict_RefusesSelfBeneficiaryBelowHeight(t *testing.T) {
	loadSettingsOnce(t)
	burn, plain := common.HexToHash("0xb1"), common.HexToHash("0xb2")
	execbridge.SetExecutor(burnExecutor{burns: map[common.Hash]int{burn: 1}})
	t.Cleanup(func() { execbridge.SetExecutor(nil) })

	cb := common.HexToAddress("0xc0")
	blk := &config.ZKBlock{BlockNumber: 50, CoinbaseAddr: &cb, Transactions: []config.Transaction{{Hash: plain}, {Hash: burn}}}

	setContractValueRulesHeight(t, 0)
	_, err := PredictContractCreatedAccounts(context.Background(), blk)
	var refused *RefusedTxsError
	if !errors.As(err, &refused) || len(refused.Txs) != 1 || refused.Txs[0].Hash != burn {
		t.Fatalf("want the self-beneficiary tx refused, got %v", err)
	}

	setContractValueRulesHeight(t, 50)
	if _, err := PredictContractCreatedAccounts(context.Background(), blk); err != nil {
		t.Fatalf("from the height the tx is proposed, got %v", err)
	}
}
