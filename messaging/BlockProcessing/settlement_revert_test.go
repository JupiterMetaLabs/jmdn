package BlockProcessing

import (
	"context"
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"gossipnode/config"
	"gossipnode/metrics"
)

// The revert error wraps ErrContractValueSettlement and the fold's class, its
// text is what it was before the classes, and the reason is the class's
// label. The counter itself is bumped by applyContractTx after the commit
// (applygate TestContractValueRules_NonConservingFoldReverts and
// TestContractValueRules_FoldFailureRevertsTx).
func TestNoteSettlementRevert_Classes(t *testing.T) {
	loadSettingsOnce(t)
	sender, contract, zkvm, coinbase := common.HexToAddress("0x01"), common.HexToAddress("0x02"), common.HexToAddress("0x03"), common.HexToAddress("0x04")

	// Minting: the contract ends with 3 wei more than anyone paid.
	_, minted := config.FoldContractExecutionWithBurn(
		map[common.Address]*big.Int{sender: big.NewInt(1000), contract: big.NewInt(7)},
		map[common.Address]*big.Int{contract: big.NewInt(10)},
		nil, sender, zkvm, coinbase, big.NewInt(10), nil)
	// Insolvent: value conserved, the gas fee takes the sender below 0.
	_, insolvent := config.FoldContractExecution(
		map[common.Address]*big.Int{sender: big.NewInt(10)},
		map[common.Address]*big.Int{sender: big.NewInt(0), contract: big.NewInt(10)},
		sender, zkvm, coinbase, big.NewInt(1), nil)
	// Invalid input: a negative burn.
	_, invalid := config.FoldContractExecutionWithBurn(nil, nil, big.NewInt(-1), sender, zkvm, coinbase, nil, nil)

	cases := []struct {
		name   string
		ferr   error
		class  error
		reason string
	}{
		{"minting", minted, config.ErrValueNotConserved, metrics.ContractFoldRevertValueNotConserved},
		{"insolvent", insolvent, config.ErrFoldInsolvent, metrics.ContractFoldRevertInsolvent},
		{"invalid", invalid, config.ErrFoldInvalidInput, metrics.ContractFoldRevertOther},
		{"unclassified", errors.New("some other failure"), nil, metrics.ContractFoldRevertOther},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.ferr == nil {
				t.Fatal("the fold did not fail")
			}
			reason, err := noteSettlementRevert(context.Background(), common.HexToHash("0xab"), 42, 2, c.ferr)
			if reason != c.reason {
				t.Fatalf("reason %q, want %q", reason, c.reason)
			}
			if !errors.Is(err, ErrContractValueSettlement) || !errors.Is(err, c.ferr) {
				t.Fatalf("revert error %v must wrap ErrContractValueSettlement and the fold error", err)
			}
			if c.class != nil && !errors.Is(err, c.class) {
				t.Fatalf("revert error %v must wrap %v", err, c.class)
			}
			if want := ErrContractValueSettlement.Error() + ": " + c.ferr.Error(); err.Error() != want {
				t.Fatalf("revert text %q, want %q", err.Error(), want)
			}
		})
	}
}
