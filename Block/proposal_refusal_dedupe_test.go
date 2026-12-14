package Block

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
	"gossipnode/messaging/BlockProcessing"
)

// readsSender reports every tx as a successful contract call that reads its
// sender's balance (as a value-carrying call does).
type readsSender struct{}

func (readsSender) IsContractTx(*config.Transaction) bool { return true }

func (readsSender) ExecuteTx(_ context.Context, tx *config.Transaction, _ execbridge.BlockExecContext) (*execbridge.ExecResult, error) {
	return &execbridge.ExecResult{Handled: true, Success: true,
		StateReads: []execbridge.StateKey{{Addr: *tx.From, Kind: execbridge.StateBalance}}}, nil
}

// readsSenderRefusalBlock sets tx_gas_rules_height 5 and
// contract_value_rules_height 0, installs readsSender, and returns block 5 with
// three txs of one sender: the first is proposed, the second is held back
// (retry), the third breaks the gas price floor (refused for good).
func readsSenderRefusalBlock(t *testing.T) *config.ZKBlock {
	t.Helper()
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
	oldGas, oldVal := cfg.Consensus.TxGasRulesHeight, cfg.Consensus.ContractValueRulesHeight
	cfg.Consensus.TxGasRulesHeight, cfg.Consensus.ContractValueRulesHeight = 5, 0
	t.Cleanup(func() { cfg.Consensus.TxGasRulesHeight, cfg.Consensus.ContractValueRulesHeight = oldGas, oldVal })
	execbridge.SetExecutor(readsSender{})
	t.Cleanup(func() { execbridge.SetExecutor(nil) })

	s := common.HexToAddress("0x5e")
	to := common.HexToAddress("0xc0de")
	mk := func(h byte, nonce uint64, price int64) config.Transaction {
		f := s
		return config.Transaction{Hash: common.Hash{h}, From: &f, To: &to, Nonce: nonce, GasLimit: 21000, GasPrice: big.NewInt(price), Value: big.NewInt(0)}
	}
	cb, zk := common.HexToAddress("0xcb"), common.HexToAddress("0x2c")
	return &config.ZKBlock{BlockNumber: 5, CoinbaseAddr: &cb, ZKVMAddr: &zk, Transactions: []config.Transaction{
		mk(1, 0, 1_000_000_000), // proposed; writes the sender's balance
		mk(2, 1, 1_000_000_000), // reads it: held back, sender held
		mk(3, 2, 0),             // breaks the price floor: refused for good
	}}
}

// A tx refused by the gas rules is reported once, for good (no retry), even
// when an earlier tx of its sender is held back; and it is not simulated.
func TestStampProposal_GasRuleRefusalReportedOnce(t *testing.T) {
	blk := readsSenderRefusalBlock(t)

	err := stampProposalAccountNonces(context.Background(), blk)
	var r *BlockProcessing.RefusedTxsError
	if !errors.As(err, &r) {
		t.Fatalf("want refusals, got %v", err)
	}
	seen := map[common.Hash]int{}
	for _, x := range r.Txs {
		seen[x.Hash]++
		if x.Hash == (common.Hash{3}) && x.Retry {
			t.Fatalf("gas-rule refusal must not be retry: %+v", r.Txs)
		}
		if x.Hash == (common.Hash{2}) && !x.Retry {
			t.Fatalf("dependent tx must be retry: %+v", r.Txs)
		}
	}
	if seen[common.Hash{2}] != 1 || seen[common.Hash{3}] != 1 || seen[common.Hash{1}] != 0 {
		t.Fatalf("each refused hash once, the first not at all: %+v", r.Txs)
	}
}
