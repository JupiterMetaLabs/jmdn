// MODULE: config/contract_fold
// PURPOSE: Single source of truth for folding a contract transaction's effects
// into authoritative ledger balances (EVM integration P2, "persist now").
//
// The deterministic EVM runs at gas price 0 (gas is charged by the protocol, not
// inside the VM), so the executor's absolute post-execution balances reflect ONLY
// native-value movements (msg.value transfers, internal .transfer/.call{value},
// selfdestruct, creation-with-value) — never gas. This function takes those
// absolute value balances and applies the protocol gas fee on top, using the
// SAME config.GasFee/SplitFee formula as the plain-transfer path, so the two can
// never disagree on a wei (the divergence class this whole module guards against).
//
// It is a PURE function of its inputs and fails closed on any violation:
//   - native-coin conservation: the EVM must not mint or burn native coin, so the
//     value deltas must sum to zero;
//   - solvency: no account may end negative (sender must afford value + gas).
package config

import (
	"bytes"
	"errors"
	"fmt"
	"math/big"
	"sort"

	"github.com/ethereum/go-ethereum/common"
)

// Classes of fold failure. Every error the fold returns is a *FoldError that
// unwraps to exactly one of these, so a caller can tell an accounting defect
// (value not conserved) from a sender that cannot pay (insolvent) with
// errors.Is. The error text is unchanged by the class.
var (
	// ErrValueNotConserved: the value deltas do not sum to minus the recorded
	// burn, i.e. the execution created native coin or removed more than it
	// recorded. With a correct executor this does not happen; it points at an
	// accounting defect in the executor or the contract state DB.
	ErrValueNotConserved = errors.New("contract fold: native value not conserved")

	// ErrFoldInsolvent: an account would end with a negative balance (the
	// sender cannot pay its value plus gas, or an underflow).
	ErrFoldInsolvent = errors.New("contract fold: account would end negative")

	// ErrFoldInvalidInput: a negative burned value or gas fee was passed in.
	ErrFoldInvalidInput = errors.New("contract fold: invalid input")
)

// FoldError is the error FoldContractExecution and FoldContractExecutionWithBurn
// return. Class is one of ErrValueNotConserved, ErrFoldInsolvent or
// ErrFoldInvalidInput (errors.Is matches it); the other fields carry the
// numbers for logging and are set only for their class.
type FoldError struct {
	Class error

	// ErrValueNotConserved: the sum of the EVM's value deltas, and the burn
	// the execution recorded (0 when none). Conserved means DeltaSum == -Burned.
	DeltaSum *big.Int
	Burned   *big.Int

	// ErrFoldInsolvent: the lowest-addressed account that would end negative,
	// and that balance.
	Account common.Address
	Balance *big.Int

	msg string
}

func (e *FoldError) Error() string { return e.msg }
func (e *FoldError) Unwrap() error { return e.Class }

// FoldContractExecution reconciles a contract tx's EVM value movements and its
// protocol gas fee into final ABSOLUTE ledger balances, deterministically.
//
//	pre       — authoritative pre-tx ledger balances for EVERY account that will
//	            be touched (sender, value recipients, zkvm, coinbase/recipients).
//	            A missing account is treated as balance 0.
//	evmAbs    — the executor's absolute post-execution balances (GetBalanceChanges),
//	            seeded from the same ledger, reflecting value moves only (no gas).
//	sender    — the tx sender, charged the gas fee.
//	zkvmAddr  — recipient of the ZKVM fee share (floor(gasFee/2)).
//	coinbase  — coinbase for the coinbase-side share when recipients is empty.
//	gasFee    — total gas fee (config.GasFee); nil == 0.
//	recipients— optional weighted fee recipients (SplitFee distributes to them).
//
// Returns the final absolute balances for exactly the touched accounts.
// Fail-closed errors: value not conserved (mint/burn), or an ending negative
// balance (insolvent sender / underflow). Each is a *FoldError whose class
// (ErrValueNotConserved, ErrFoldInsolvent, ErrFoldInvalidInput) errors.Is
// matches.
func FoldContractExecution(
	pre map[common.Address]*big.Int,
	evmAbs map[common.Address]*big.Int,
	sender, zkvmAddr, coinbase common.Address,
	gasFee *big.Int,
	recipients []FeeRecipient,
) (map[common.Address]*big.Int, error) {
	return FoldContractExecutionWithBurn(pre, evmAbs, nil, sender, zkvmAddr, coinbase, gasFee, recipients)
}

// FoldContractExecutionWithBurn is FoldContractExecution for an execution that
// removed burned wei from circulation (execbridge.ExecResult.BurnedValue: a
// SELFDESTRUCT naming the contract itself as beneficiary). Conservation then
// requires the value deltas to sum to exactly -burned: value may leave
// circulation only by the recorded amount, and never be created. burned nil
// means 0, which is FoldContractExecution. A negative burned is refused.
func FoldContractExecutionWithBurn(
	pre map[common.Address]*big.Int,
	evmAbs map[common.Address]*big.Int,
	burned *big.Int,
	sender, zkvmAddr, coinbase common.Address,
	gasFee *big.Int,
	recipients []FeeRecipient,
) (map[common.Address]*big.Int, error) {
	if burned != nil && burned.Sign() < 0 {
		return nil, &FoldError{Class: ErrFoldInvalidInput, msg: fmt.Sprintf("contract fold: negative burned value %s", burned)}
	}
	get := func(m map[common.Address]*big.Int, a common.Address) *big.Int {
		if v, ok := m[a]; ok && v != nil {
			return v
		}
		return new(big.Int)
	}

	// 1. Value deltas from the EVM (evmAbs - pre) must NET TO ZERO: the EVM only
	//    MOVES native coin between accounts, never creates or destroys it. A
	//    non-zero sum means the executor minted/burned coin — refuse (this is the
	//    exact silent-divergence class the audit flagged, PRE-4).
	final := make(map[common.Address]*big.Int, len(evmAbs)+len(recipients)+2)
	valueSum := new(big.Int)
	for addr, abs := range evmAbs {
		if abs == nil {
			abs = new(big.Int)
		}
		delta := new(big.Int).Sub(abs, get(pre, addr))
		valueSum.Add(valueSum, delta)
		final[addr] = new(big.Int).Set(abs) // start from the EVM's post-value balance
	}
	if burned != nil {
		valueSum.Add(valueSum, burned)
	}
	if valueSum.Sign() != 0 {
		deltaSum := new(big.Int).Sub(valueSum, orZero(burned))
		burn := new(big.Int).Set(orZero(burned))
		return nil, &FoldError{
			Class:    ErrValueNotConserved,
			DeltaSum: deltaSum,
			Burned:   burn,
			msg:      fmt.Sprintf("contract fold: native value not conserved (delta sum=%s, recorded burn=%s); EVM must not mint coin or burn more than it records", deltaSum, burn),
		}
	}

	// ensure returns the working absolute balance for addr, seeding from evmAbs
	// (already in final) else from pre.
	ensure := func(addr common.Address) *big.Int {
		if v, ok := final[addr]; ok {
			return v
		}
		v := new(big.Int).Set(get(pre, addr))
		final[addr] = v
		return v
	}

	// 2. Charge the gas fee to the sender and distribute it via the ONE fee
	//    formula. SplitFee guarantees zkvmShare + Σcredits == gasFee, so the gas
	//    leg also nets to zero — total conservation holds.
	fee := gasFee
	if fee == nil {
		fee = new(big.Int)
	}
	// NEW-10: a negative gas fee is never valid. Fail closed instead of silently
	// skipping the charge (which would make the tx free) or crediting the sender.
	if fee.Sign() < 0 {
		return nil, &FoldError{Class: ErrFoldInvalidInput, msg: fmt.Sprintf("contract fold: negative gasFee %s is invalid", fee)}
	}
	if fee.Sign() > 0 {
		ensure(sender).Sub(ensure(sender), fee)

		zkvmShare, credits := SplitFee(fee, coinbase, recipients)
		ensure(zkvmAddr).Add(ensure(zkvmAddr), zkvmShare)
		for _, c := range credits {
			ensure(c.Addr).Add(ensure(c.Addr), c.Amount)
		}
	}

	// 3. Solvency: no account may end negative (sender could not afford value+gas,
	//    or an underflow slipped through). Fail closed. The lowest negative
	//    address is reported, so every node names the same account (the text
	//    reaches the receipt's revert reason from contract_value_rules_height).
	var negative []common.Address
	for addr, bal := range final {
		if bal.Sign() < 0 {
			negative = append(negative, addr)
		}
	}
	if len(negative) > 0 {
		sort.Slice(negative, func(i, j int) bool { return bytes.Compare(negative[i][:], negative[j][:]) < 0 })
		addr, bal := negative[0], final[negative[0]]
		return nil, &FoldError{
			Class:   ErrFoldInsolvent,
			Account: addr,
			Balance: new(big.Int).Set(bal),
			msg:     fmt.Sprintf("contract fold: account %s would end with a negative balance %s (insufficient funds for value+gas)", addr.Hex(), bal),
		}
	}
	return final, nil
}

func orZero(v *big.Int) *big.Int {
	if v == nil {
		return new(big.Int)
	}
	return v
}
