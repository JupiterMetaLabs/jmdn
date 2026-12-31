package BlockProcessing

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/JupiterMetaLabs/ion"
	"github.com/ethereum/go-ethereum/common"
	gethtypes "github.com/ethereum/go-ethereum/core/types"

	"gossipnode/DB_OPs"
	"gossipnode/DB_OPs/thebegateway"
	"gossipnode/config"
	"gossipnode/config/settings"
	"gossipnode/execbridge"
	"gossipnode/metrics"
)

// contractBlockGasLimit is the block gas limit exposed to the EVM (GASLIMIT
// opcode) during contract execution. Matches the SmartContract EVM default.
const contractBlockGasLimit = uint64(30_000_000)

// acctNotFound mirrors the not-found check used elsewhere in this package
// (processTransaction snapshot loop): a missing account is a fresh account, not
// a hard error.
func acctNotFound(err error) bool {
	// Canonical matcher: KV ("key not found") AND SQL ("no rows in result set").
	// A first-time contract address read from the SQL-backed store surfaces the
	// latter, which the old narrow check missed → the deploy was rejected.
	return err != nil && DB_OPs.IsNotFound(err)
}

// ErrUnstampedNewAccount marks a contract tx that was applied as REVERTED
// because its execution created an account with no block-carried ART identity
// (post-activation backstop; see unstampedAccountRevertActive).
var ErrUnstampedNewAccount = errors.New("contract execution created an account with no block-carried ART identity")

// unstampedAccountRevertActive reports whether the deterministic backstop applies
// at blockNumber: a contract tx whose execution creates an unstamped account is
// applied as an EVM revert instead of failing the whole block. A FLEET-AGREED
// consensus parameter (consensus.evm_unstamped_account_revert_height): 0 = off
// (legacy whole-block failure, unchanged).
//
// No IsLoaded fallback (D-80): a consensus gate must not quietly pick a branch
// when configuration is missing. settings.Get() panics before Load — the same
// fail-closed behaviour as contractExecContext, which reads settings on this path
// before this gate is ever reached.
func unstampedAccountRevertActive(blockNumber uint64) bool {
	h := settings.Get().Consensus.EVMUnstampedAccountRevertHeight
	return h != 0 && blockNumber >= h
}

// ErrContractValueSettlement marks a contract tx applied as REVERTED because its
// native value could not be settled (contractValueRulesActive). The revert's
// error wraps both this and the fold error, whose class (config.ErrValueNotConserved,
// config.ErrFoldInsolvent, config.ErrFoldInvalidInput) errors.Is matches.
var ErrContractValueSettlement = errors.New("contract value settlement failed")

// settlementRevertReason maps a fold error to its
// metrics.ContractFoldRevertsTotal reason label (a fixed set).
func settlementRevertReason(ferr error) string {
	switch {
	case errors.Is(ferr, config.ErrValueNotConserved):
		return metrics.ContractFoldRevertValueNotConserved
	case errors.Is(ferr, config.ErrFoldInsolvent):
		return metrics.ContractFoldRevertInsolvent
	default:
		return metrics.ContractFoldRevertOther
	}
}

// noteSettlementRevert logs a successful contract execution that block apply
// turns into a status-0 revert because its native value could not be settled
// (contractValueRulesActive). It returns the revert's
// metrics.ContractFoldRevertsTotal reason, which the caller counts once the
// reverted tx is committed, and the error the revert carries:
// ErrContractValueSettlement wrapping the fold error, so both match errors.Is.
// It does not decide anything; the revert happens whatever it logs.
//
// A value-not-conserved fold is logged at ERROR with the delta and the burn:
// the execution created value or removed more than it recorded, which is an
// accounting defect in the executor or the contract state DB, not something
// the sender did. Every other class is logged at WARN.
func noteSettlementRevert(ctx context.Context, txHash common.Hash, blockNumber uint64, valueAccounts int, ferr error) (string, error) {
	reason := settlementRevertReason(ferr)
	fields := []ion.Field{
		ion.String("tx_hash", txHash.Hex()),
		ion.Uint64("block_number", blockNumber),
		ion.String("reason", reason),
		ion.Int("value_accounts", valueAccounts),
		ion.String("function", "BlockProcessing.applyContractTx"),
	}
	var fe *config.FoldError
	hasDetail := errors.As(ferr, &fe)
	switch reason {
	case metrics.ContractFoldRevertValueNotConserved:
		if hasDetail {
			fields = append(fields,
				ion.String("delta_sum", fe.DeltaSum.String()),
				ion.String("recorded_burn", fe.Burned.String()))
		}
		logger().Error(ctx, "Contract tx native value NOT CONSERVED — applying as REVERTED; the executor or contract state DB mis-accounted value, investigate", ferr, fields...)
	case metrics.ContractFoldRevertInsolvent:
		if hasDetail {
			fields = append(fields,
				ion.String("account", fe.Account.Hex()),
				ion.String("balance", fe.Balance.String()))
		}
		logger().Warn(ctx, "Contract tx value settlement failed — applying as REVERTED", append(fields, ion.String("error", ferr.Error()))...)
	default:
		logger().Warn(ctx, "Contract tx value settlement failed — applying as REVERTED", append(fields, ion.String("error", ferr.Error()))...)
	}
	return reason, fmt.Errorf("%w: %w", ErrContractValueSettlement, ferr)
}

// contractValueRulesActive reports whether a contract tx at blockNumber settles
// its native value under the newer rules (consensus.contract_value_rules_height;
// 0 = off): value removed by a self-beneficiary SELFDESTRUCT is accounted for,
// and any other settlement failure applies the tx as a revert instead of
// failing the block. Same fail-closed settings read as
// unstampedAccountRevertActive.
func contractValueRulesActive(blockNumber uint64) bool {
	h := settings.Get().Consensus.ContractValueRulesHeight
	return h != 0 && blockNumber >= h
}

// contractExecContext is the ONE constructor of the EVM block environment for a
// contract tx. Shared by the apply path and the sequencer's pre-consensus
// prediction so both execute against an identical context.
func contractExecContext(blockNumber uint64, blockHash common.Hash, blockTimestamp int64, coinbase common.Address, txIndex int) execbridge.BlockExecContext {
	return execbridge.BlockExecContext{
		ChainID:     settings.Get().Network.ChainID,
		BlockNumber: blockNumber,
		BlockHash:   blockHash,
		Time:        blockTimestamp,
		Coinbase:    coinbase,
		TxIndex:     txIndex,
		GasLimit:    contractBlockGasLimit,
	}
}

// sortedAddrs returns m's keys in ascending byte order (deterministic iteration).
func sortedAddrs(m map[common.Address]*big.Int) []common.Address {
	out := make([]common.Address, 0, len(m))
	for a := range m {
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return bytes.Compare(out[i][:], out[j][:]) < 0 })
	return out
}

// loadContractTouched stages every touched account and returns its pre-balance.
// An account absent from the store is created from its block-carried ART identity;
// one with no carried identity is NOT created and is returned in unstamped
// (sorted, deterministic) for the caller to decide. A non-not-found read error or
// an unparseable balance is returned as err (fail closed).
func loadContractTouched(stage *txStage, touched []common.Address, accountNonces map[common.Address]uint64, isDeploy bool, deployed common.Address, ts int64) (*txStage, map[common.Address]*big.Int, []common.Address, error) {
	pre := make(map[common.Address]*big.Int)
	var unstamped []common.Address
	seen := make(map[common.Address]bool)
	for _, a := range touched {
		if seen[a] {
			continue
		}
		seen[a] = true
		doc, gerr := stage.get(a)
		if gerr != nil || doc == nil {
			if gerr != nil && !acctNotFound(gerr) {
				return nil, nil, nil, fmt.Errorf("load account %s: %w", a.Hex(), gerr)
			}
			// New account's ART identity is the block-carried monotonic ordinal the
			// sequencer stamped (EnrichBlockAccountNoncesWithPredicted, including the
			// deployed contract and execution-created accounts). No local mint.
			artNonce, ok := accountNonces[a]
			if !ok || artNonce == 0 {
				unstamped = append(unstamped, a)
				continue
			}
			accType := "user"
			if isDeploy && a == deployed {
				accType = "contract"
			}
			doc = &DB_OPs.Account{
				Nonce:       artNonce,
				DIDAddress:  "did:jmdt:metamask:" + a.Hex(),
				Address:     a,
				Balance:     "0",
				AccountType: accType,
				CreatedAt:   ts,
				UpdatedAt:   ts,
			}
			stage.put(doc)
		}
		b := new(big.Int)
		if doc.Balance != "" {
			if _, ok := b.SetString(doc.Balance, 10); !ok {
				return nil, nil, nil, fmt.Errorf("bad balance %q for %s", doc.Balance, a.Hex())
			}
		}
		pre[a] = b
	}
	sort.Slice(unstamped, func(i, j int) bool { return bytes.Compare(unstamped[i][:], unstamped[j][:]) < 0 })
	return stage, pre, unstamped, nil
}

// applyContractTx applies a contract transaction (deployment, or a call to an
// address holding code) on the consensus apply path — audit EVM-01 wiring, P2.
//
// It executes deterministically via the execbridge executor (local-ledger state,
// block-derived context — EVM-A16/EVM-29/EVM-30), then folds the resulting native
// value movements + the protocol gas fee through config.FoldContractExecution
// (the ONE fee formula, with conservation + solvency fail-closed guards), and
// commits the contract state, the absolute account docs and the tx_processed
// marker under one recovery record (DB_OPs.ApplyContractTx).
//
// Preconditions: the caller (processTransaction) holds DB_OPs.LockStateApply, has
// confirmed the tx is not already processed, and has set the processing marker.
// Any inconsistency returns an error so the WHOLE block fails (determinism); a
// reverted EVM execution is NOT an error — it still charges gas and commits.
//
// Newly-created accounts (the deployed contract, or a value recipient not seen
// before) take their FastSync ART identity ONLY from the block-carried nonce map
// (a monotonic ordinal the sequencer stamps in DB_OPs.EnrichBlockAccountNonces,
// which now also stamps the CREATE-deterministic deployed-contract address); there
// is no local mint, and the apply path fails closed if the identity is absent.
func applyContractTx(
	span_ctx context.Context,
	tx config.Transaction,
	coinbaseAddr, zkvmAddr common.Address,
	feeRecipients []config.FeeRecipient,
	accountsClient *config.PooledConnection,
	blockNumber uint64,
	blockHash common.Hash,
	txIndex int,
	blockTimestamp int64,
	accountNonces map[common.Address]uint64,
) error {
	sender := *tx.From
	ts := blockTimestamp * int64(time.Second)
	fail := func(format string, args ...interface{}) error {
		cleanupProcessingMarkers(span_ctx, accountsClient, tx.Hash.String())
		return fmt.Errorf(format, args...)
	}

	// 1. Execute deterministically through the seam. The context comes from the
	//    SAME helper the sequencer's pre-consensus prediction uses
	//    (PredictContractCreatedAccounts), so both see an identical EVM block env.
	res, err := execbridge.Get().ExecuteTx(span_ctx, &tx, contractExecContext(blockNumber, blockHash, blockTimestamp, coinbaseAddr, txIndex))
	if err != nil {
		return fail("contract tx %s execution error: %w", tx.Hash.Hex(), err)
	}
	if res == nil || !res.Handled {
		return fail("contract executor declined tx %s (IsContractTx/ExecuteTx disagree)", tx.Hash.Hex())
	}

	gasFee := config.GasFee(tx.Type, tx.GasLimit, tx.GasPrice, tx.MaxFee, tx.MaxPriorityFee)
	isDeploy := tx.To == nil

	// Native value movements (absolute) — only on success; a reverted tx moves no
	// value and pays gas only.
	evmAbs := make(map[common.Address]*big.Int)
	if res.Success {
		for a, v := range res.BalanceChanges {
			if v != nil {
				evmAbs[a] = new(big.Int).Set(v)
			}
		}
	}

	// 2. Assemble the touched accounts: sender, zkvm, coinbase, fee recipients
	//    (the fee-path base set), then the EXECUTION-touched accounts: every
	//    value-touched address (internal CALL{value}, SELFDESTRUCT beneficiary,
	//    CREATE/CREATE2 child funded with value) and, on a successful deployment,
	//    the new contract.
	base := []common.Address{sender, zkvmAddr, coinbaseAddr}
	for _, r := range feeRecipients {
		base = append(base, r.Addr)
	}
	touched := append([]common.Address{}, base...)
	touched = append(touched, sortedAddrs(evmAbs)...)
	if res.Success && isDeploy && res.ContractAddress != (common.Address{}) {
		touched = append(touched, res.ContractAddress)
	}

	// 3. Load pre-balances (staging docs), creating new accounts from the
	//    block-carried identity (no local mint).
	stage, pre, unstamped, lerr := loadContractTouched(newTxStage(accountsClient), touched, accountNonces, isDeploy, res.ContractAddress, ts)
	if lerr != nil {
		return fail("contract tx %s: %w", tx.Hash.Hex(), lerr)
	}
	if len(unstamped) > 0 {
		// A new account created DURING execution carries no block-carried ART
		// identity. The sequencer's pre-consensus prediction
		// (PredictContractCreatedAccounts) stamps every account a contract tx creates
		// when simulated against the pre-block state, so this is reached only when
		// the prediction could not see it (e.g. the tx depends on an earlier tx in
		// the SAME block) or the block came from a pre-upgrade sequencer.
		if !unstampedAccountRevertActive(blockNumber) {
			// Legacy rule (pre-activation): fail the whole block, unchanged.
			return fail("contract tx %s: new account %s has no block-carried ART identity", tx.Hash.Hex(), unstamped[0].Hex())
		}
		// Deterministic backstop (post-activation): treat the tx exactly like an EVM
		// revert — discard its execution effects (value moves, created accounts,
		// contract storage), charge gas, bump the sender nonce, status-0 receipt.
		//
		// Determinism rests on THREE inputs, all of which must agree fleet-wide:
		//   1. the block-carried AccountNonces (identical bytes on every node);
		//   2. the EVM result (deterministic given identical pre-state);
		//   3. the node's local account store — `unstamped` only collects addresses
		//      stage.get MISSES, so an account present on some nodes and absent on
		//      others sends them down different branches (D-79).
		// (3) holds whenever pre-state is consistent, which (2) already requires. A
		// node whose account store differs is caught BEFORE it can take a different
		// branch here: the P2.5 state fingerprint folds every account (membership
		// included), so it halts on the first producer-stamped block after the
		// divergence (TestInternalCreate_BackstopDivergentStoreHalts). That check
		// runs only for fingerprint-stamped blocks (always, while the EVM executor
		// is enabled) — so confirm the accounts table is consistent fleet-wide
		// before choosing an activation height.
		logger().Warn(span_ctx, "Contract tx created an account with no block-carried ART identity — applying as REVERTED (deterministic backstop)",
			ion.String("tx_hash", tx.Hash.Hex()),
			ion.String("account", unstamped[0].Hex()),
			ion.Int("unstamped_accounts", len(unstamped)),
			ion.Uint64("block_number", blockNumber),
			ion.String("function", "BlockProcessing.applyContractTx"))
		res = &execbridge.ExecResult{
			Handled: true,
			Success: false,
			GasUsed: res.GasUsed,
			Err:     fmt.Errorf("%w: %s", ErrUnstampedNewAccount, unstamped[0].Hex()),
		}
		evmAbs = map[common.Address]*big.Int{}
		stage, pre, unstamped, lerr = loadContractTouched(newTxStage(accountsClient), base, accountNonces, isDeploy, common.Address{}, ts)
		if lerr != nil {
			return fail("contract tx %s: %w", tx.Hash.Hex(), lerr)
		}
		if len(unstamped) > 0 {
			// A fee-path account (sender/coinbase/zkvm/fee recipient) is new and
			// unstamped — enrichment always stamps these, so this is a malformed
			// block. Fail closed as before.
			return fail("contract tx %s: new account %s has no block-carried ART identity", tx.Hash.Hex(), unstamped[0].Hex())
		}
	}

	// 4. Stale-nonce guard (mirror deductFromSender): fail the block if the
	//    sender's account nonce already moved past this tx.
	if senderDoc, _ := stage.get(sender); senderDoc != nil && tx.Nonce < senderDoc.TxNonce {
		return fail("%w: contract tx nonce %d < account nonce %d", ErrStaleNonce, tx.Nonce, senderDoc.TxNonce)
	}

	// 5. Fold native value + gas into final absolute balances (fail-closed on
	//    non-conservation or insolvency).
	//
	//    From consensus.contract_value_rules_height, value removed by a
	//    self-beneficiary SELFDESTRUCT is accounted for (the fold allows exactly
	//    that amount to leave circulation), and a fold that still fails applies
	//    the tx as a status-0 revert instead of failing the block: gas is
	//    charged, nothing else moves, and no contract state is committed (it is
	//    staged below only for a successful tx). Below the height, both
	//    fail the whole block, as before. noteSettlementRevert logs and counts
	//    each such revert by class; it does not change which txs revert.
	valueRules := contractValueRulesActive(blockNumber)
	var burned *big.Int
	if valueRules && res.Success && res.BurnedValue != nil {
		burned = res.BurnedValue
	}
	final, ferr := config.FoldContractExecutionWithBurn(pre, evmAbs, burned, sender, zkvmAddr, coinbaseAddr, gasFee, feeRecipients)
	settlementRevert := "" // metrics.ContractFoldRevertsTotal reason, counted after the commit
	if ferr != nil && valueRules && res.Success {
		reason, revertErr := noteSettlementRevert(span_ctx, tx.Hash, blockNumber, len(evmAbs), ferr)
		settlementRevert = reason
		res = &execbridge.ExecResult{
			Handled: true,
			Success: false,
			GasUsed: res.GasUsed,
			Err:     revertErr,
		}
		evmAbs = map[common.Address]*big.Int{}
		stage, pre, unstamped, lerr = loadContractTouched(newTxStage(accountsClient), base, accountNonces, isDeploy, common.Address{}, ts)
		if lerr != nil {
			return fail("contract tx %s: %w", tx.Hash.Hex(), lerr)
		}
		if len(unstamped) > 0 {
			return fail("contract tx %s: new account %s has no block-carried ART identity", tx.Hash.Hex(), unstamped[0].Hex())
		}
		if senderDoc, _ := stage.get(sender); senderDoc != nil && tx.Nonce < senderDoc.TxNonce {
			return fail("%w: contract tx nonce %d < account nonce %d", ErrStaleNonce, tx.Nonce, senderDoc.TxNonce)
		}
		final, ferr = config.FoldContractExecution(pre, evmAbs, sender, zkvmAddr, coinbaseAddr, gasFee, feeRecipients)
	}
	if ferr != nil {
		return fail("contract tx %s fold: %w", tx.Hash.Hex(), ferr)
	}

	// 6. Write final balances onto the staged docs.
	for a, bal := range final {
		doc, derr := stage.get(a)
		if derr != nil || doc == nil {
			return fail("contract tx %s: staged account %s vanished before commit", tx.Hash.Hex(), a.Hex())
		}
		doc.Balance = bal.String()
		doc.UpdatedAt = ts
		stage.put(doc)
	}

	// 7. Sender nonce + sent-count bump for the committed tx (mirror
	//    deductFromSender), then identity-heal from the block-carried nonce.
	if senderDoc, _ := stage.get(sender); senderDoc != nil {
		senderDoc.TxNonce = tx.Nonce + 1
		senderDoc.TxCountSent = senderDoc.TxCountSent + 1
		senderDoc.UpdatedAt = ts
		stage.put(senderDoc)
	}
	adoptCarriedNonce(span_ctx, stage, &sender, accountNonces)

	// 8. Commit. Every deterministic check has passed (fold conservation and
	//    solvency, block-carried ART identity, stale nonce), so a rejected block
	//    never reaches this point with this tx's writes. The contract state, the
	//    account docs, the tx_processed marker, the event logs and the receipt are
	//    committed under ONE recovery record (DB_OPs.ApplyContractTx): a crash
	//    before the record is saved leaves nothing applied, a crash after it is
	//    completed from the record at boot. The contract is never executed twice.
	var state []DB_OPs.ContractStateOp
	if res.Success {
		if res.StageState == nil {
			return fail("contract tx %s: executor returned no staged contract state", tx.Hash.Hex())
		}
		writes, sErr := res.StageState()
		if sErr != nil {
			return fail("contract tx %s: stage contract state: %w", tx.Hash.Hex(), sErr)
		}
		state = make([]DB_OPs.ContractStateOp, len(writes))
		for i, w := range writes {
			state[i] = DB_OPs.ContractStateOp{Key: w.Key, Value: w.Value}
		}
	}
	logs, lErr := stampContractLogs(res, tx.Hash, blockNumber, blockHash, txIndex)
	if lErr != nil {
		// Nothing of this tx is written yet.
		return fail("contract tx %s: %w", tx.Hash.Hex(), lErr)
	}
	applied, aErr := DB_OPs.ApplyContractTx(&DB_OPs.ContractTxApply{
		TxHash:      tx.Hash.String(),
		AppliedAt:   time.Now().UTC().Unix(),
		BlockNumber: blockNumber,
		BlockHash:   blockHash.Hex(),
		Success:     res.Success,
		State:       state,
		Docs:        stage.staged(),
		Logs:        logs,
		Receipt:     contractReceipt(res, &tx, isDeploy, logs, blockNumber, txIndex, blockTimestamp),
	})
	// Flag the block once a SUCCESSFUL contract tx is applied or bound to be:
	// neither its contract state nor the accounts it credited (arbitrary third
	// parties, a deployed contract: outside affectedAccountsForBlock) can be rolled
	// back (D-858 review B2). A reverted tx only pays gas, which the rollback
	// covers. On any other error nothing was written, so there is no flag.
	if res.Success && (aErr == nil || errors.Is(aErr, DB_OPs.ErrContractApplyPending)) {
		markContractStateCommitted(blockHash)
	}
	if aErr != nil {
		forgetLogIndex()
		return fail("contract tx %s atomic commit failed: %w", tx.Hash.Hex(), aErr)
	}
	noteLogIndexUsed(blockHash, uint(len(logs)))
	cleanupProcessingMarkers(span_ctx, accountsClient, tx.Hash.String())
	// Counted only once the reverted tx is committed, so a block that fails
	// before this point does not count a revert that never landed. A block
	// rolled back after it and applied again counts it again.
	if settlementRevert != "" {
		metrics.ContractFoldRevertsTotal.WithLabelValues(settlementRevert).Inc()
	}

	// 9. The event logs (eth_getLogs, eth_subscribe) and the receipt row are
	//    best-effort: derived indexes must not fail a committed tx.
	//    eth_getTransactionReceipt falls back to reconstruction if the row is
	//    absent.
	if wErr := applied.LogsErr; wErr != nil {
		logger().Warn(span_ctx, "persist event logs failed",
			ion.String("tx", tx.Hash.Hex()), ion.String("err", wErr.Error()))
	}
	if rErr := applied.ReceiptErr; rErr != nil {
		// The block row is stored only AFTER all txs are applied (broadcast.go:
		// "process transactions BEFORE storing the block"), so this write's
		// FK on blocks fails on the first attempt by construction and lands
		// via the outbox once StoreZKBlock has run. That is expected; only an
		// error that was NOT enqueued is worth a warning.
		if strings.Contains(rErr.Error(), "enqueued to outbox") {
			logger().Info(span_ctx, "contract receipt deferred to outbox (block row not yet stored)",
				ion.String("tx", tx.Hash.Hex()))
		} else {
			logger().Warn(span_ctx, "persist contract receipt failed",
				ion.String("tx", tx.Hash.Hex()), ion.String("err", rErr.Error()))
		}
	}

	logger().Info(span_ctx, "Contract transaction applied",
		ion.String("tx_hash", tx.Hash.Hex()),
		ion.Bool("deploy", isDeploy),
		ion.Bool("success", res.Success),
		ion.String("contract", res.ContractAddress.Hex()),
		ion.Uint64("gas_used", res.GasUsed),
		ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
		ion.String("topic", TOPIC),
		ion.String("function", "BlockProcessing.applyContractTx"),
	)
	return nil
}

// stampContractLogs fills the block and tx context into a successful execution's
// raw EVM logs and returns them (nil for a revert). The StateDB only fills
// address/topics/data; without this every receipt log carried zeroed blockHash /
// transactionHash / logIndex and clients could not key events. logIndex is
// BLOCK-wide (geth semantics), so it continues from the previous contract tx in
// the same block.
func stampContractLogs(res *execbridge.ExecResult, txHash common.Hash, blockNumber uint64, blockHash common.Hash, txIndex int) ([]*gethtypes.Log, error) {
	if !res.Success || len(res.Logs) == 0 {
		return nil, nil
	}
	first, err := firstLogIndex(blockHash, blockNumber, uint(txIndex))
	if err != nil {
		return nil, err
	}
	for i, l := range res.Logs {
		if l == nil {
			continue
		}
		l.BlockNumber = blockNumber
		l.BlockHash = blockHash
		l.TxHash = txHash
		l.TxIndex = uint(txIndex)
		l.Index = first + uint(i)
	}
	return res.Logs, nil
}

// contractReceipt builds the contract_receipts row of an executed contract tx.
func contractReceipt(res *execbridge.ExecResult, tx *config.Transaction, isDeploy bool, logs []*gethtypes.Log, blockNumber uint64, txIndex int, blockTimestamp int64) *thebegateway.ContractReceiptRecord {
	rec := &thebegateway.ContractReceiptRecord{
		TxHash:      tx.Hash.Hex(),
		BlockNumber: blockNumber,
		TxIndex:     int16(txIndex),
		GasUsed:     strconv.FormatUint(res.GasUsed, 10),
		CreatedAt:   time.Unix(blockTimestamp, 0).UTC(),
	}
	if !res.Success {
		if res.Err != nil {
			rec.RevertReason = res.Err.Error()
		}
		return rec
	}
	rec.Status = 1
	if isDeploy && res.ContractAddress != (common.Address{}) {
		a := res.ContractAddress.Hex()
		rec.ContractAddress = &a
	}
	if len(logs) > 0 {
		if b, err := json.Marshal(logs); err == nil {
			rec.Logs = b
		}
	}
	return rec
}

// ── block-wide log index ─────────────────────────────────────────────────────
//
// eth_getTransactionReceipt.logs[].logIndex and eth_getLogs are defined as the
// log's position within the BLOCK, not the tx. Block application is sequential
// (under LockStateApply) and txs are applied in block order, so a single
// counter keyed by block hash is enough: it resets when a new block starts.

var logIdx struct {
	mu    sync.Mutex
	block common.Hash
	next  uint
}

// firstLogIndex returns the block-wide index of the first log of the tx at
// txIndex in blockHash. The counter only lives in memory, so when this process
// has not counted the block yet (its first contract tx, a restart in the
// middle of the block, or a failed commit) it continues after the logs the block's earlier txs
// already stored.
func firstLogIndex(blockHash common.Hash, blockNumber uint64, txIndex uint) (uint, error) {
	logIdx.mu.Lock()
	defer logIdx.mu.Unlock()
	if logIdx.block != blockHash {
		next := uint(0)
		if txIndex > 0 {
			var err error
			// On an error the counter stays unset, so the next attempt reads again.
			if next, err = DB_OPs.NextStoredLogIndex(blockHash, blockNumber, txIndex); err != nil {
				return 0, err
			}
		}
		logIdx.block, logIdx.next = blockHash, next
	}
	return logIdx.next, nil
}

// forgetLogIndex drops the counter after a failed commit, so the next contract tx
// counts from the stored logs. The failed tx may still be completed from its
// record, with the indexes stamped in it, and this counter would not know.
func forgetLogIndex() {
	logIdx.mu.Lock()
	logIdx.block, logIdx.next = common.Hash{}, 0
	logIdx.mu.Unlock()
}

// noteLogIndexUsed counts the n logs of a committed tx of blockHash.
func noteLogIndexUsed(blockHash common.Hash, n uint) {
	logIdx.mu.Lock()
	defer logIdx.mu.Unlock()
	if logIdx.block == blockHash {
		logIdx.next += n
	}
}
