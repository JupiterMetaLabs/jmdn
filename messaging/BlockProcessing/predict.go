package BlockProcessing

import (
	"context"
	"fmt"

	"github.com/ethereum/go-ethereum/common"

	"gossipnode/config"
	"gossipnode/execbridge"
)

// PredictContractCreatedAccounts is the SEQUENCER-side, pre-consensus prediction
// of every account a block's contract transactions touch DURING EVM execution:
// value recipients of internal calls (CALL{value}), SELFDESTRUCT beneficiaries,
// value-funded CREATE/CREATE2 children, and deployed contracts. The result is fed
// to DB_OPs.EnrichBlockAccountNoncesWithPredicted so each of those accounts that
// does not exist yet receives a canonical, block-carried ART ordinal BEFORE the
// committee votes. Validators only READ AccountNonces at apply, so blocks
// stamped this way are accepted unchanged by validators on older builds.
//
// Each contract tx is executed with the SAME context helper the apply path uses
// (contractExecContext) against the node's committed state. ExecuteTx commits
// nothing: contract state is behind ExecResult.CommitState, which is never
// called here, and balances are only returned, never written.
//
// LIMITATION (deliberate): each tx is simulated against the PRE-BLOCK state, not
// on top of the earlier txs in the same block. A tx whose execution depends on an
// earlier tx of the same block can therefore touch an address this prediction
// did not see; the apply path then applies that tx as a deterministic revert
// (EVMUnstampedAccountRevertHeight) instead of failing the block. Below
// consensus.contract_value_rules_height a contract tx that reads state an
// earlier tx of the block writes is held back instead (RefusedTx.Retry), so
// every contract tx proposed there was simulated exactly.
//
// The returned addresses are an over-approximation input to enrichment, which
// assigns ordinals only to the ones absent from the store; existing accounts are
// stamped with their stored identity exactly as for top-level senders/receivers.
//
// Errors: a non-nil error means a deterministic state read failed during
// simulation (fail closed: the caller rejects the proposal and the orchestrator
// retries). An EVM revert is NOT an error — a reverted tx moves no value.
func PredictContractCreatedAccounts(ctx context.Context, block *config.ZKBlock) ([]common.Address, error) {
	return PredictContractCreatedAccountsExcluding(ctx, block, nil)
}

// PredictContractCreatedAccountsExcluding is PredictContractCreatedAccounts
// for a block whose txs in skip are already refused for good by the caller
// (they will not be in the proposed block). They are not simulated, record no
// writes and are not reported again.
func PredictContractCreatedAccountsExcluding(ctx context.Context, block *config.ZKBlock, skip map[common.Hash]struct{}) ([]common.Address, error) {
	if block == nil || !execbridge.Enabled() {
		return nil, nil
	}
	if block.CoinbaseAddr == nil {
		return nil, fmt.Errorf("predict created accounts: block %d has no coinbase", block.BlockNumber)
	}
	ex := execbridge.Get()
	seen := make(map[common.Address]struct{})
	var out []common.Address
	add := func(a common.Address) {
		if a == (common.Address{}) {
			return
		}
		if _, ok := seen[a]; ok {
			return
		}
		seen[a] = struct{}{}
		out = append(out, a)
	}
	valueRules := contractValueRulesActive(block.BlockNumber)
	var refused []RefusedTx

	// Below consensus.contract_value_rules_height a self-beneficiary
	// SELFDESTRUCT makes the value fold fail at apply, after the committee has
	// certified the block, and block apply halts once an earlier contract tx of
	// the block has committed. Such a tx must stay out of the proposal, and
	// that needs the simulation to be exact. Each tx is simulated on the
	// pre-block state, which equals its state at apply only when no earlier tx
	// of the block changed anything it reads. So, below the height, the
	// sequencer tracks what every earlier tx writes and holds back (for the
	// next block) any contract tx that reads one of those, or that calls code
	// an earlier tx created. Every contract tx it proposes was then simulated
	// exactly, and a self-beneficiary SELFDESTRUCT in it is seen. From the
	// height the fold accounts for the burn and reverts any other failure, so
	// none of this applies.
	var written map[execbridge.StateKey]struct{}
	write := func(k execbridge.StateKey) { written[k] = struct{}{} }
	writeBalance := func(a *common.Address) {
		if a != nil {
			write(execbridge.StateKey{Addr: *a, Kind: execbridge.StateBalance})
		}
	}
	// A credit can make an empty account non-empty; the sequencer cannot tell
	// cheaply, so a credited account's existence counts as written.
	writeCredit := func(a *common.Address) {
		if a != nil {
			writeBalance(a)
			write(execbridge.StateKey{Addr: *a, Kind: execbridge.StateExistence})
		}
	}
	feeWrites := func() {
		writeCredit(block.CoinbaseAddr)
		writeCredit(block.ZKVMAddr)
		for j := range block.FeeRecipients {
			writeCredit(&block.FeeRecipients[j].Addr)
		}
	}
	senderWrites := func(tx *config.Transaction) {
		if tx.From != nil {
			writeBalance(tx.From)
			write(execbridge.StateKey{Addr: *tx.From, Kind: execbridge.StateNonce})
		}
	}
	if !valueRules {
		written = make(map[execbridge.StateKey]struct{})
	}

	// heldSenders are the senders of held-back txs. A later tx from the same
	// sender is held back too: proposing it would move the sender's nonce past
	// the held-back tx, which would then be stale when it comes back.
	heldSenders := make(map[common.Address]struct{})
	holdBack := func(tx *config.Transaction, reason string) {
		refused = append(refused, RefusedTx{Hash: tx.Hash, Retry: true, Reason: reason})
		if tx.From != nil {
			heldSenders[*tx.From] = struct{}{}
		}
	}

	for i := range block.Transactions {
		tx := block.Transactions[i]
		if _, skipped := skip[tx.Hash]; skipped {
			continue
		}
		if !valueRules && tx.From != nil {
			if _, held := heldSenders[*tx.From]; held {
				holdBack(&tx, "an earlier transaction from the same sender is held back")
				continue
			}
		}
		if !valueRules && tx.To != nil {
			if _, ok := written[execbridge.StateKey{Addr: *tx.To, Kind: execbridge.StateCode}]; ok {
				holdBack(&tx, "calls code an earlier transaction in this block changes")
				continue
			}
		}
		if !ex.IsContractTx(&tx) {
			if !valueRules {
				senderWrites(&tx)
				writeCredit(tx.To)
				feeWrites()
			}
			continue
		}
		res, err := ex.ExecuteTx(ctx, &tx, contractExecContext(block.BlockNumber, block.BlockHash, block.Timestamp, *block.CoinbaseAddr, i))
		if err != nil {
			return nil, fmt.Errorf("predict created accounts: simulate tx %s (index %d): %w", tx.Hash.Hex(), i, err)
		}
		if res == nil || !res.Handled {
			continue
		}
		if !valueRules {
			if k, ok := firstRead(res.StateReads, written); ok {
				holdBack(&tx, fmt.Sprintf("reads state an earlier transaction in this block changes (%s)", k.Addr.Hex()))
				continue
			}
			// Refused whatever the amount: a zero-balance self-beneficiary
			// SELFDESTRUCT still marks the pattern.
			if res.Success && res.SelfBurns > 0 {
				refused = append(refused, RefusedTx{Hash: tx.Hash, Reason: "contract execution destroys a contract with itself as beneficiary"})
				continue
			}
			senderWrites(&tx)
			feeWrites()
			if res.Success {
				for _, k := range res.StateWrites {
					write(k)
				}
				if tx.To == nil && res.ContractAddress != (common.Address{}) {
					write(execbridge.StateKey{Addr: res.ContractAddress, Kind: execbridge.StateCode})
				}
			}
		}
		if !res.Success {
			continue
		}
		for _, a := range sortedAddrs(res.BalanceChanges) {
			add(a)
		}
		if tx.To == nil {
			add(res.ContractAddress)
		}
	}
	if len(refused) > 0 {
		return nil, &RefusedTxsError{Txs: refused}
	}
	return out, nil
}

// RefusedTx is a transaction the sequencer keeps out of a proposal, with why.
// Retry means it is acceptable in a later block (it depends on an earlier
// transaction of this one); otherwise it must not be proposed again.
type RefusedTx struct {
	Hash   common.Hash
	Reason string
	Retry  bool
}

// firstRead returns the first of reads that is in written.
func firstRead(reads []execbridge.StateKey, written map[execbridge.StateKey]struct{}) (execbridge.StateKey, bool) {
	for _, k := range reads {
		if _, ok := written[k]; ok {
			return k, true
		}
	}
	return execbridge.StateKey{}, false
}

// RefusedTxsError reports the transactions that keep a block from being
// proposed. The rest of the block is acceptable: the caller tells the
// orchestrator which transactions to drop so it can propose the others.
type RefusedTxsError struct {
	Txs []RefusedTx
}

func (e *RefusedTxsError) Error() string {
	if len(e.Txs) == 0 {
		return "transactions refused"
	}
	return fmt.Sprintf("%d transaction(s) refused, first %s: %s", len(e.Txs), e.Txs[0].Hash.Hex(), e.Txs[0].Reason)
}
