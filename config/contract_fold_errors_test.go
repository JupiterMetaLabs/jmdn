package config

import (
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
)

// An execution that creates value fails with ErrValueNotConserved, carries
// the delta and the burn, and keeps the error text it had before the classes.
func TestFoldError_ValueNotConserved(t *testing.T) {
	sender, contract, zkvm, coinbase := addr(1), addr(2), addr(3), addr(4)
	pre := map[common.Address]*big.Int{sender: bi(1000), contract: bi(7)}

	// Minted: the contract gains 3 wei that nobody paid.
	_, err := FoldContractExecutionWithBurn(pre, map[common.Address]*big.Int{contract: bi(10)}, nil, sender, zkvm, coinbase, bi(10), nil)
	if !errors.Is(err, ErrValueNotConserved) || errors.Is(err, ErrFoldInsolvent) {
		t.Fatalf("minting fold: want ErrValueNotConserved only, got %v", err)
	}
	var fe *FoldError
	if !errors.As(err, &fe) || fe.DeltaSum.Int64() != 3 || fe.Burned.Sign() != 0 {
		t.Fatalf("minting fold: want DeltaSum=3 Burned=0, got %+v", fe)
	}
	want := "contract fold: native value not conserved (delta sum=3, recorded burn=0); EVM must not mint coin or burn more than it records"
	if err.Error() != want {
		t.Fatalf("error text changed:\n got %q\nwant %q", err.Error(), want)
	}

	// Removed more than recorded: 7 gone, 5 recorded.
	_, err = FoldContractExecutionWithBurn(pre, map[common.Address]*big.Int{contract: bi(0)}, bi(5), sender, zkvm, coinbase, bi(10), nil)
	if !errors.As(err, &fe) || !errors.Is(err, ErrValueNotConserved) || fe.DeltaSum.Int64() != -7 || fe.Burned.Int64() != 5 {
		t.Fatalf("unrecorded burn: want ErrValueNotConserved DeltaSum=-7 Burned=5, got %v (%+v)", err, fe)
	}
}

// A sender that cannot pay value plus gas fails with ErrFoldInsolvent, and the
// account named is the lowest negative address whatever the map order.
func TestFoldError_Insolvent(t *testing.T) {
	sender, other, zkvm, coinbase := addr(9), addr(5), addr(3), addr(4)
	pre := map[common.Address]*big.Int{sender: bi(10), other: bi(0)}
	// Value conserved (sender -10, other +10), then a gas fee of 1 takes the
	// sender to -1; "other" is not negative.
	evmAbs := map[common.Address]*big.Int{sender: bi(0), other: bi(10)}
	for i := 0; i < 20; i++ {
		_, err := FoldContractExecution(pre, evmAbs, sender, zkvm, coinbase, bi(1), nil)
		var fe *FoldError
		if !errors.Is(err, ErrFoldInsolvent) || !errors.As(err, &fe) || fe.Account != sender || fe.Balance.Int64() != -1 {
			t.Fatalf("want ErrFoldInsolvent for %s at -1, got %v (%+v)", sender.Hex(), err, fe)
		}
	}

	// Two negative accounts: the lower address is named, every time.
	low, high := addr(2), addr(8)
	pre = map[common.Address]*big.Int{low: bi(0), high: bi(0)}
	evmAbs = map[common.Address]*big.Int{low: bi(-1), high: bi(-1), addr(6): bi(2)}
	for i := 0; i < 20; i++ {
		_, err := FoldContractExecution(pre, evmAbs, addr(7), zkvm, coinbase, nil, nil)
		var fe *FoldError
		if !errors.As(err, &fe) || fe.Class != ErrFoldInsolvent || fe.Account != low {
			t.Fatalf("want the lowest negative account %s, got %v", low.Hex(), err)
		}
	}
}

func TestFoldError_InvalidInput(t *testing.T) {
	sender, zkvm, coinbase := addr(1), addr(3), addr(4)
	pre := map[common.Address]*big.Int{sender: bi(1000)}
	if _, err := FoldContractExecutionWithBurn(pre, nil, bi(-1), sender, zkvm, coinbase, nil, nil); !errors.Is(err, ErrFoldInvalidInput) {
		t.Fatalf("negative burn: want ErrFoldInvalidInput, got %v", err)
	}
	if _, err := FoldContractExecution(pre, nil, sender, zkvm, coinbase, bi(-1), nil); !errors.Is(err, ErrFoldInvalidInput) {
		t.Fatalf("negative gas fee: want ErrFoldInvalidInput, got %v", err)
	}
}
