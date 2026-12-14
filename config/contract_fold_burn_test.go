package config

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
)

// A contract holding 7 destroys itself with itself as beneficiary: its balance
// goes to 0 and no account is credited. Without the recorded burn the fold
// refuses; with it the tx settles and only gas moves on top.
func TestFoldWithBurn_SelfBeneficiary(t *testing.T) {
	sender, contract, zkvm, coinbase := addr(1), addr(2), addr(3), addr(4)
	pre := map[common.Address]*big.Int{sender: bi(1000), contract: bi(7)}
	evmAbs := map[common.Address]*big.Int{contract: bi(0)}

	if _, err := FoldContractExecution(pre, evmAbs, sender, zkvm, coinbase, bi(10), nil); err == nil {
		t.Fatal("without a recorded burn the fold must refuse")
	}
	final, err := FoldContractExecutionWithBurn(pre, evmAbs, bi(7), sender, zkvm, coinbase, bi(10), nil)
	if err != nil {
		t.Fatalf("fold with burn: %v", err)
	}
	if bal(final, contract) != 0 || bal(final, sender) != 990 || bal(final, zkvm) != 5 || bal(final, coinbase) != 5 {
		t.Fatalf("got contract=%d sender=%d zkvm=%d coinbase=%d, want 0/990/5/5",
			bal(final, contract), bal(final, sender), bal(final, zkvm), bal(final, coinbase))
	}
}

// Deployment with value whose constructor destroys the contract with itself as
// beneficiary: the sender's value is gone, the new contract ends at 0.
func TestFoldWithBurn_DeployWithValue(t *testing.T) {
	sender, zkvm, coinbase := addr(1), addr(3), addr(4)
	pre := map[common.Address]*big.Int{sender: bi(1000)}
	evmAbs := map[common.Address]*big.Int{sender: bi(995)}
	final, err := FoldContractExecutionWithBurn(pre, evmAbs, bi(5), sender, zkvm, coinbase, bi(10), nil)
	if err != nil {
		t.Fatalf("fold with burn: %v", err)
	}
	if bal(final, sender) != 985 {
		t.Fatalf("sender=%d, want 985", bal(final, sender))
	}
}

// The recorded burn allows exactly that amount to leave circulation: a burn
// that does not match the deltas, a negative burn, or minted value all refuse.
func TestFoldWithBurn_RefusesMismatch(t *testing.T) {
	sender, contract, zkvm, coinbase := addr(1), addr(2), addr(3), addr(4)
	pre := map[common.Address]*big.Int{sender: bi(1000), contract: bi(7)}
	evmAbs := map[common.Address]*big.Int{contract: bi(0)}
	for _, burned := range []int64{6, 8, 0} {
		if _, err := FoldContractExecutionWithBurn(pre, evmAbs, bi(burned), sender, zkvm, coinbase, bi(10), nil); err == nil {
			t.Fatalf("burn %d for a 7 wei loss must refuse", burned)
		}
	}
	if _, err := FoldContractExecutionWithBurn(pre, evmAbs, bi(-7), sender, zkvm, coinbase, bi(10), nil); err == nil {
		t.Fatal("negative burn must refuse")
	}
	minted := map[common.Address]*big.Int{contract: bi(9)}
	if _, err := FoldContractExecutionWithBurn(pre, minted, bi(0), sender, zkvm, coinbase, bi(10), nil); err == nil {
		t.Fatal("minted value must refuse")
	}
}

// A nil burn is FoldContractExecution.
func TestFoldWithBurn_NilIsPlainFold(t *testing.T) {
	sender, contract, zkvm, coinbase := addr(1), addr(2), addr(3), addr(4)
	pre := map[common.Address]*big.Int{sender: bi(1000), contract: bi(0)}
	evmAbs := map[common.Address]*big.Int{sender: bi(900), contract: bi(100)}
	a, err1 := FoldContractExecution(pre, evmAbs, sender, zkvm, coinbase, bi(10), nil)
	b, err2 := FoldContractExecutionWithBurn(pre, evmAbs, nil, sender, zkvm, coinbase, bi(10), nil)
	if err1 != nil || err2 != nil {
		t.Fatalf("errs %v %v", err1, err2)
	}
	for k, v := range a {
		if b[k].Cmp(v) != 0 {
			t.Fatalf("%s: %s vs %s", k.Hex(), v, b[k])
		}
	}
}
