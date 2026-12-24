// Package evmexec implements execbridge.ContractExecutor over the in-tree EVM
// for the consensus apply path (audit EVM-01 wiring, phase P1c).
//
// It is the deterministic bridge the block-apply path calls for contract txs:
//   - state comes from a fresh ContractDB seeded from the LOCAL committed ledger
//     (contractDB.NewContractDBWithAccountSource), never the DID gRPC read
//     (EVM-A16); a state-read error FAILS CLOSED (the tx is aborted);
//   - the block context is fully block-derived (no time.Now / no network),
//     including Random so the VM runs Shanghai, not London (EVM-29);
//   - gas is intrinsic + execution gas via core.IntrinsicGas (EVM-30);
//   - it NEVER writes balances — it returns absolute BalanceChanges for the
//     caller to fold through config.FoldContractExecution under the state-apply
//     lock (P2), so the executor is not a second, divergent balance writer.
//
// UNTESTED-FOR-COMPILE: this file (and everything it imports: go-ethereum/vm,
// core, contractDB) requires a CGO build the sandbox cannot run. It is written
// against APIs pinned via `go doc`. Host gate:
//
//	CGO_ENABLED=1 go build ./SmartContract/evmexec/ ./execbridge/
package evmexec

import (
	"context"
	"fmt"
	"math"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	gethcore "github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"

	"gossipnode/DB_OPs/contractDB"
	"gossipnode/SmartContract/internal/evm"
	"gossipnode/config"
	"gossipnode/execbridge"
	"gossipnode/internal/txrules"
)

// Executor is the apply-path EVM contract executor. Construct it with New and
// register it via execbridge.SetExecutor when cfg.Contracts.Enabled.
type Executor struct {
	chainID int
	evm     *evm.EVMExecutor

	// newContractDB returns a FRESH apply-path ContractDB per tx, seeded from the
	// local committed ledger (NewContractDBWithAccountSource). Supplied by the
	// node so this package does not hard-depend on the ledger/repo wiring.
	newContractDB func() (*contractDB.ContractDB, error)

	// hasCode reports whether addr holds contract code, over local committed
	// state — deterministic (no network). Used by IsContractTx.
	hasCode func(addr common.Address) bool
}

// New builds an apply-path executor. It panics if the EVM would run with
// Cancun or a later fork (requirePreCancunForkSet): the node must not start
// executing contracts under rules the self-burn accounting does not support.
func New(chainID int, newContractDB func() (*contractDB.ContractDB, error), hasCode func(common.Address) bool) *Executor {
	ev := evm.NewEVMExecutor(chainID)
	if err := requirePreCancunForkSet(ev.ChainConfig, ev.VMConfig); err != nil {
		panic(fmt.Sprintf("evmexec: %v", err))
	}
	return &Executor{
		chainID:       chainID,
		evm:           ev,
		newContractDB: newContractDB,
		hasCode:       hasCode,
	}
}

// requirePreCancunForkSet refuses an EVM configuration that enables Cancun or
// any later fork, or EIP-6780 on its own.
//
// The self-burn accounting (contractDB.ContractDB.SelfBurns, settled in block
// apply from consensus.contract_value_rules_height) depends on the pre-Cancun
// SELFDESTRUCT: the beneficiary is credited BEFORE the contract is debited,
// and a debit with no credit before it is a self-beneficiary burn. Cancun's
// SELFDESTRUCT (EIP-6780) debits an existing contract before crediting the
// beneficiary, so every ordinary SELFDESTRUCT would be recorded as a burn and
// the fold would revert it. Enabling Cancun therefore needs order-independent
// burn detection first.
//
// The rules are evaluated at the largest block number and time, so a fork
// scheduled for any future block or time counts as enabled.
func requirePreCancunForkSet(cfg *params.ChainConfig, vmCfg vm.Config) error {
	if cfg == nil {
		return fmt.Errorf("nil EVM chain config")
	}
	r := cfg.Rules(new(big.Int).SetUint64(math.MaxUint64), true, math.MaxUint64)
	for _, f := range []struct {
		name string
		on   bool
	}{
		{"Cancun", r.IsCancun}, {"Prague", r.IsPrague}, {"Osaka", r.IsOsaka},
		{"Amsterdam", r.IsAmsterdam}, {"Bogota", r.IsBogota}, {"UBT", r.IsUBT},
	} {
		if f.on {
			return fmt.Errorf("the EVM chain config enables %s; the self-burn accounting supports only the pre-Cancun SELFDESTRUCT", f.name)
		}
	}
	for _, eip := range vmCfg.ExtraEips {
		if eip == 6780 {
			return fmt.Errorf("the EVM config enables EIP-6780; the self-burn accounting supports only the pre-Cancun SELFDESTRUCT")
		}
	}
	return nil
}

var _ execbridge.ContractExecutor = (*Executor)(nil)

// Register assembles the apply-path executor and installs it as the process-wide
// contract executor. Call once at startup ONLY when cfg.Contracts.Enabled — with
// the flag off, the seam stays on execbridge's no-op and the apply path is
// unchanged (non-breaking). src is the local-ledger balance source (EVM-A16),
// repo the contract-state repository, hasCode the deterministic code-presence
// check (contractDB.HasCode). The repo is reused across txs; a fresh ContractDB
// (fresh in-memory stateObjects) is built per tx.
func Register(chainID int, src contractDB.AccountReader, repo contractDB.StateRepository, hasCode func(common.Address) bool) {
	newDB := func() (*contractDB.ContractDB, error) {
		return contractDB.NewContractDBWithAccountSource(src, repo), nil
	}
	execbridge.SetExecutor(New(chainID, newDB, hasCode))
}

// IsContractTx reports whether tx must go through ExecuteTx: a deployment
// (To == nil) or a call to an address that holds code. Pure + deterministic.
func (e *Executor) IsContractTx(tx *config.Transaction) bool {
	if tx == nil {
		return false
	}
	if tx.To == nil {
		return true // contract creation
	}
	return e.hasCode != nil && e.hasCode(*tx.To)
}

// ExecuteTx runs tx against a fresh local-ledger-backed StateDB and returns its
// effects. It NEVER commits balances; BalanceChanges are absolute post-exec
// balances (value moves only — the VM runs at gas price 0) for the caller to
// fold through config.FoldContractExecution. A reverted tx returns Success=false
// with no balance changes (the caller still charges the flat gas fee).
func (e *Executor) ExecuteTx(_ context.Context, tx *config.Transaction, bctx execbridge.BlockExecContext) (*execbridge.ExecResult, error) {
	if tx == nil {
		return &execbridge.ExecResult{Handled: false}, nil
	}
	cdb, err := e.newContractDB()
	if err != nil {
		return nil, fmt.Errorf("evmexec: build state db: %w", err)
	}
	// Renamed from SetTxContext in the go-ethereum v1.17.5 migration: vm.StateDB now
	// declares SetTxContext(common.Hash, int, uint32) with different meaning, so
	// ContractDB's block-context setter was renamed to keep the block number.
	cdb.SetBlockContext(tx.Hash, bctx.BlockNumber)

	var caller common.Address
	if tx.From != nil {
		caller = *tx.From
	}
	value := tx.Value
	if value == nil {
		value = new(big.Int)
	}
	gasLimit := config.EffectiveGasLimit(tx.GasLimit)
	isCreate := tx.To == nil

	// From consensus.tx_gas_rules_height the EVM runs with the gas left after the
	// intrinsic gas (as go-ethereum's state transition does), and a transaction
	// whose limit does not cover it is a status-0 revert charged its full limit.
	// Block validation refuses such a transaction first (txrules.Check), so the
	// revert branch is a backstop. Below the height the EVM gets the full limit,
	// as before.
	gasRules := txrules.Active(bctx.BlockNumber)
	execGas := gasLimit
	var ruleIntrinsic uint64
	if gasRules {
		ig, ierr := txrules.IntrinsicGas(tx)
		if ierr == nil {
			ierr = txrules.CheckStatic(tx)
		}
		if ierr != nil {
			return &execbridge.ExecResult{
				Handled: true,
				Success: false,
				GasUsed: gasLimit,
				Err:     fmt.Errorf("evmexec: tx %s: %w", tx.Hash.Hex(), ierr),
			}, nil
		}
		ruleIntrinsic = ig
		execGas = gasLimit - ig
	}

	det := evm.DetBlockContext{
		BlockNumber: bctx.BlockNumber,
		Time:        bctx.Time,
		Coinbase:    bctx.Coinbase,
		GasLimit:    bctx.GasLimit,
		BaseFee:     nil,            // 0 (flat fee model; fee charged by the caller)
		Random:      bctx.BlockHash, // EVM-29: block-derived PREVRANDAO -> Shanghai
		GetHash:     nil,            // deterministic zero-hash for historical lookups
	}

	// From consensus.tx_gas_rules_height the intrinsic gas includes the access
	// list, so the EVM must also honour it, as go-ethereum's StateDB.Prepare
	// does: warm the sender, the call target, the precompiles, the coinbase
	// (EIP-3651) and every access-list address and slot before execution.
	// Below the height nothing is warmed, as before.
	if gasRules {
		warmAccessList(cdb, e.evm.ChainConfig.Rules(new(big.Int).SetUint64(bctx.BlockNumber), true, uint64(bctx.Time)), caller, tx.To, bctx.Coinbase, tx.AccessList)
	}

	var exec *evm.ExecutionResult
	if isCreate {
		exec, err = e.evm.DeployContractWithContext(cdb, det, caller, tx.Data, value, execGas)
	} else {
		exec, err = e.evm.ExecuteContractWithContext(cdb, det, caller, *tx.To, tx.Data, value, execGas)
	}

	// EVM-A16 fail-closed: a non-deterministic state read aborts the tx BEFORE any
	// effect is reported, so no node commits state derived from a defaulted read.
	if dberr := cdb.DBError(); dberr != nil {
		// Non-deterministic infra failure — return it as the FUNCTION error so the
		// caller ABORTS the block fail-closed, NOT as res.Err with a nil error (which
		// the caller reads as a revert). A revert is deterministic — every node agrees
		// and charges gas identically — but a transient read error is not, so reverting
		// on only the erroring node would diverge balances from healthy nodes.
		return &execbridge.ExecResult{Handled: true, Success: false},
			fmt.Errorf("evmexec: aborting contract tx %s: deterministic state read failed: %w", tx.Hash.Hex(), dberr)
	}

	// EVM-30: intrinsic gas (Shanghai: Homestead + EIP-2028 + EIP-3860 enabled)
	// plus execution gas. Informational for receipts; the ledger fee is the flat
	// config.GasFee (gasLimit-based) applied by the caller.
	// go-ethereum v1.17.5 replaced the (isContractCreation, isHomestead, isEIP2028,
	// isEIP3860) booleans with (from, to, value, rules). The mapping is exact for
	// this chain: isContractCreation <-> to == nil, isHomestead <-> rules.IsHomestead,
	// isEIP2028 <-> rules.IsIstanbul, isEIP3860 <-> rules.IsShanghai — all three true
	// under NewChainConfig (Homestead and Istanbul at block 0, ShanghaiTime 0). from
	// and value are read only under rules.IsAmsterdam (intrinsicBaseGasEIP2780), which
	// JMDT does not activate, so the returned gas is identical to the pre-upgrade call.
	// isMerge=true is correct: LondonBlock is 0 and the apply path always threads a
	// non-nil Random (EVM-29).
	rules := e.evm.ChainConfig.Rules(new(big.Int).SetUint64(bctx.BlockNumber), true, uint64(bctx.Time))
	// Overflow is immaterial: value only feeds the Amsterdam-gated path above.
	value256, _ := uint256.FromBig(value)
	intrinsic, gerr := gethcore.IntrinsicGas(tx.Data, nil, nil, caller, tx.To, value256, rules)
	if gerr != nil {
		return &execbridge.ExecResult{
			Handled: true,
			Success: false,
			Err:     fmt.Errorf("evmexec: intrinsic gas for tx %s: %w", tx.Hash.Hex(), gerr),
		}, nil
	}
	if gasRules {
		intrinsic = ruleIntrinsic
	}
	gasUsed := intrinsic
	if exec != nil {
		gasUsed += exec.GasUsed
	}

	res := &execbridge.ExecResult{Handled: true, GasUsed: gasUsed, StateReads: bridgeKeys(cdb.StateReads())}

	// Carry the EVM logs so the APPLY path can persist the receipt through the
	// gateway 2PC path (→ SQL contract_receipts), the same synchronous path
	// blocks/txs/accounts use. The executor deliberately no longer writes the
	// receipt itself: its only persistence was cdb.WriteReceipt → the canonical-log
	// (cassata) append, which needs an async projector Runner this deployment does
	// not run, so the row never reached SQL and eth_getTransactionReceipt fell back
	// to reconstruction. See applyContractTx → DB_OPs.WriteContractReceipt.
	res.Logs = cdb.Logs()

	// A reverted / errored execution pays gas but moves no value and commits no
	// contract state.
	if err != nil || exec == nil || exec.Error != nil {
		res.Success = false
		if exec != nil && exec.Error != nil {
			res.Err = exec.Error
		} else if err != nil {
			res.Err = err
		}
		return res, nil
	}

	// Success: report the absolute balance changes for the caller to fold + apply,
	// and DEFER the contract-state commit (NEW-2: commit-after-fold). Committing here
	// — before the caller's fold + atomic account apply — orphans contract state if any
	// later step fails (non-conservation, missing block-carried ART identity,
	// atomic-commit I/O): the rejected block's contract writes stay durably applied.
	// GetBalanceChanges reads the in-memory dirty objects, so it is valid BEFORE the
	// commit. The caller stages the contract writes (StageState) and commits them
	// together with the accounts and the tx marker (DB_OPs.ApplyContractTx).
	changes := make(map[common.Address]*big.Int)
	for addr, bal := range cdb.GetBalanceChanges() {
		if bal != nil {
			changes[addr] = bal.ToBig()
		}
	}

	res.Success = true
	res.BalanceChanges = changes
	res.StateWrites = bridgeKeys(cdb.StateWrites())
	if n, burned := cdb.SelfBurns(); n > 0 {
		res.SelfBurns = n
		res.BurnedValue = burned.ToBig()
	}
	// deleteEmptyObjects stays false: committed state must not depend on the
	// stateObject deleted flag, whose revert behaviour changed in beta.8 without
	// an activation height (TestRevertedSelfDestruct_ApplyCommitMatchesBeta7).
	res.StageState = func() ([]execbridge.StateWrite, error) {
		writes, _, err := cdb.StageCommit(false)
		if err != nil {
			return nil, err
		}
		out := make([]execbridge.StateWrite, len(writes))
		for i, w := range writes {
			out[i] = execbridge.StateWrite{Key: w.Key, Value: w.Value}
		}
		return out, nil
	}
	res.CommitState = func() (common.Hash, error) { return cdb.CommitToDB(false) }
	if isCreate {
		res.ContractAddress = exec.ContractAddr
	}
	return res, nil
}

// bridgeKeys converts ContractDB state keys to the execbridge form.
func bridgeKeys(ks []contractDB.StateKey) []execbridge.StateKey {
	out := make([]execbridge.StateKey, len(ks))
	for i, k := range ks {
		out[i] = execbridge.StateKey{Addr: k.Addr, Kind: execbridge.StateKeyKind(k.Kind), Slot: k.Slot}
	}
	return out
}

// warmAccessList pre-warms what go-ethereum's StateDB.Prepare warms for a
// transaction under Berlin/Shanghai rules: the sender, the destination (for a
// call), the active precompiles, the coinbase (EIP-3651) and the transaction's
// access list.
func warmAccessList(cdb *contractDB.ContractDB, rules params.Rules, sender common.Address, dst *common.Address, coinbase common.Address, al config.AccessList) {
	cdb.AddAddressToAccessList(sender)
	if dst != nil {
		cdb.AddAddressToAccessList(*dst)
	}
	for _, p := range vm.ActivePrecompiles(rules) {
		cdb.AddAddressToAccessList(p)
	}
	for _, t := range al {
		cdb.AddAddressToAccessList(t.Address)
		for _, k := range t.StorageKeys {
			cdb.AddSlotToAccessList(t.Address, k)
		}
	}
	if rules.IsShanghai {
		cdb.AddAddressToAccessList(coinbase)
	}
}
