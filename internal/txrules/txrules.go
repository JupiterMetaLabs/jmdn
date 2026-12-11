// Package txrules holds the transaction gas rules that apply from
// consensus.tx_gas_rules_height on: the gas limit must cover the intrinsic gas,
// creation code is bounded (EIP-3860), and the effective gas price has a floor.
//
// The rules are consensus rules once active: a block carrying a transaction that
// breaks one is invalid (Security.CheckZKBlockValidation), and the EVM runs with
// the gas left after the intrinsic gas (SmartContract/evmexec). Every node must
// therefore use the same activation height. Before it, IntrinsicGas and
// CheckStatic are still used at transaction admission, which only decides what a
// node accepts, not what a block may contain.
package txrules

import (
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	gethcore "github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"

	"gossipnode/config"
	"gossipnode/config/settings"
)

const (
	// MaxInitCodeSize is the largest creation code a transaction may carry
	// (EIP-3860: twice the 24576-byte code size limit).
	MaxInitCodeSize = params.MaxInitCodeSize

	// MinGasPriceWei is the lowest effective gas price (config.EffectiveGasPrice)
	// a transaction may pay once the rules are active: 1 gwei, the protocol's
	// fallback price.
	MinGasPriceWei = config.FallbackGasPriceWei
)

// rules are the EVM rules the chain runs (SmartContract/internal/evm
// NewChainConfig: every fork up to Shanghai active, Cancun off). Only the flags
// IntrinsicGas reads matter: Homestead (creation base cost), Istanbul (EIP-2028
// calldata price), Shanghai (EIP-3860 initcode word cost) and Amsterdam (off).
// The full set must still equal what NewChainConfig yields, so the two cannot
// drift apart unnoticed (SmartContract/evmexec TestForkSet_TxrulesMatchesChainConfig).
var rules = params.Rules{
	IsHomestead:      true,
	IsEIP150:         true,
	IsEIP155:         true,
	IsEIP158:         true,
	IsEIP2929:        true,
	IsByzantium:      true,
	IsConstantinople: true,
	IsPetersburg:     true,
	IsIstanbul:       true,
	IsBerlin:         true,
	IsLondon:         true,
	IsMerge:          true,
	IsShanghai:       true,
}

// ForkRules returns the fork flags IntrinsicGas prices against. It exists so
// a test can check them against the chain config the EVM executes with.
func ForkRules() params.Rules { return rules }

// Configured reports whether consensus.tx_gas_rules_height is set (non-zero).
func Configured() bool {
	return settings.Get().Consensus.TxGasRulesHeight != 0
}

// Active reports whether the rules apply to a block at blockNumber
// (consensus.tx_gas_rules_height; 0 = never).
func Active(blockNumber uint64) bool {
	h := settings.Get().Consensus.TxGasRulesHeight
	return h != 0 && blockNumber >= h
}

// IntrinsicGas is the gas a transaction costs before any EVM execution: the
// base cost (21000, or 53000 for a creation), calldata, the EIP-3860 initcode
// word cost, and the access list. Same computation as go-ethereum's state
// transition.
func IntrinsicGas(tx *config.Transaction) (uint64, error) {
	if tx == nil {
		return 0, fmt.Errorf("nil transaction")
	}
	var al types.AccessList
	if len(tx.AccessList) > 0 {
		al = make(types.AccessList, 0, len(tx.AccessList))
		for _, t := range tx.AccessList {
			al = append(al, types.AccessTuple{Address: t.Address, StorageKeys: t.StorageKeys})
		}
	}
	var from common.Address
	if tx.From != nil {
		from = *tx.From
	}
	value := new(uint256.Int)
	if tx.Value != nil && tx.Value.Sign() > 0 {
		if v, overflow := uint256.FromBig(tx.Value); !overflow {
			value = v
		}
	}
	return gethcore.IntrinsicGas(tx.Data, al, nil, from, tx.To, value, rules)
}

// CheckStatic checks the rules that do not depend on fees: the gas limit (or
// the fallback limit when it is 0) covers the intrinsic gas, and creation code
// is at most MaxInitCodeSize bytes.
func CheckStatic(tx *config.Transaction) error {
	if tx == nil {
		return fmt.Errorf("nil transaction")
	}
	if tx.To == nil && len(tx.Data) > MaxInitCodeSize {
		return fmt.Errorf("creation code is %d bytes, more than %d", len(tx.Data), MaxInitCodeSize)
	}
	intrinsic, err := IntrinsicGas(tx)
	if err != nil {
		return fmt.Errorf("intrinsic gas: %w", err)
	}
	if limit := config.EffectiveGasLimit(tx.GasLimit); limit < intrinsic {
		return fmt.Errorf("gas limit %d is below the intrinsic gas %d", limit, intrinsic)
	}
	return nil
}

// CheckPrice checks that the effective gas price is at least MinGasPriceWei.
func CheckPrice(tx *config.Transaction) error {
	if tx == nil {
		return fmt.Errorf("nil transaction")
	}
	p := config.EffectiveGasPrice(tx.Type, tx.GasPrice, tx.MaxFee, tx.MaxPriorityFee)
	if p.Cmp(big.NewInt(MinGasPriceWei)) < 0 {
		return fmt.Errorf("effective gas price %s wei is below the minimum %d wei", p, MinGasPriceWei)
	}
	return nil
}

// Check applies every rule to tx for a block at blockNumber. It returns nil
// when the rules are not active at that height.
func Check(tx *config.Transaction, blockNumber uint64) error {
	if !Active(blockNumber) {
		return nil
	}
	if err := CheckStatic(tx); err != nil {
		return err
	}
	return CheckPrice(tx)
}
