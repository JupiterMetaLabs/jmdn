package Block

import (
	"context"
	"errors"
	"fmt"

	"github.com/JupiterMetaLabs/ion"
	"github.com/ethereum/go-ethereum/common"

	"gossipnode/DB_OPs"
	"gossipnode/config"
	"gossipnode/config/settings"
	"gossipnode/execbridge"
	"gossipnode/internal/txrules"
	"gossipnode/messaging/BlockProcessing"
	"gossipnode/metrics"
)

// errProposalPrediction marks a stampProposalAccountNonces failure in the
// contract-execution prediction step (a state read failed during simulation);
// callers map it to "unavailable / retry". Any other error is an enrichment
// failure.
var errProposalPrediction = errors.New("failed to predict contract-created accounts")

// stampProposalAccountNonces is the ONE pre-consensus ART-identity step for every
// proposal ingress — HTTP processZKBlock (Server.go) and gRPC
// BlockServer.ProcessBlock (grpc_server.go). Both MUST call this and nothing else
// for AccountNonces: when the HTTP path moved to predicted enrichment and the
// gRPC path kept the old call, gRPC-proposed blocks lost the execution-created
// accounts and hit the block-936 failure again (D-78).
// TestProposalIngress_UsesSharedNonceStamp pins that both handlers call it.
//
// It stamps a canonical identity for every distinct sender/receiver, buddy
// reward-split recipient (block.FeeRecipients — so it must run AFTER
// attachAVCConsensusFields), and every account the block's contract txs touch
// during EVM execution (internal CALL{value} recipients, SELFDESTRUCT
// beneficiaries, value-funded CREATE/CREATE2 children, deployed contracts),
// predicted by simulating each contract tx without committing. AccountNonces is
// advisory (outside BlockHash and ConsensusHash), so this changes neither.
//
// Fail-closed: any error means the block must not be proposed.
//
// A *BlockProcessing.RefusedTxsError (returned unwrapped) lists transactions
// that must not be proposed: from consensus.tx_gas_rules_height, any that
// breaks the gas rules (txrules.Check), and, below
// consensus.contract_value_rules_height, a contract transaction whose execution
// destroys a contract with itself as beneficiary. The caller reports them to
// the orchestrator so it can drop them and propose the rest. Each refused
// proposal attempt adds its transactions to jmdn_sequencer_txs_refused_total
// (countRefusedTxs).
func stampProposalAccountNonces(ctx context.Context, block *config.ZKBlock) error {
	var refused []BlockProcessing.RefusedTx
	ruleRefused := make(map[common.Hash]struct{})
	for i := range block.Transactions {
		if err := txrules.Check(&block.Transactions[i], block.BlockNumber); err != nil {
			refused = append(refused, BlockProcessing.RefusedTx{Hash: block.Transactions[i].Hash, Reason: err.Error()})
			ruleRefused[block.Transactions[i].Hash] = struct{}{}
		}
	}
	// The gas-rule refusals are dropped for good: the prediction leaves them out
	// (no simulation, no writes), so it never reports them again as retry.
	predicted, err := BlockProcessing.PredictContractCreatedAccountsExcluding(ctx, block, ruleRefused)
	var rerr *BlockProcessing.RefusedTxsError
	if errors.As(err, &rerr) {
		refused = append(refused, rerr.Txs...)
		err = nil
	}
	if len(refused) > 0 {
		countRefusedTxs(refused)
		return &BlockProcessing.RefusedTxsError{Txs: refused}
	}
	if err != nil {
		return fmt.Errorf("%w: %v", errProposalPrediction, err)
	}
	if err := DB_OPs.EnrichBlockAccountNoncesWithPredicted(block, predicted); err != nil {
		return fmt.Errorf("failed to enrich block with account nonces: %w", err)
	}
	return nil
}

// countRefusedTxs adds one refused proposal attempt to
// jmdn_sequencer_txs_refused_total: each distinct transaction once, as
// "refused" if any entry for it is refused for good, else as "retry". In memory
// only (no DB access, no log line); runs only when a proposal is refused.
func countRefusedTxs(refused []BlockProcessing.RefusedTx) {
	retryOnly := make(map[common.Hash]bool, len(refused))
	for _, t := range refused {
		if prev, ok := retryOnly[t.Hash]; ok {
			retryOnly[t.Hash] = prev && t.Retry
			continue
		}
		retryOnly[t.Hash] = t.Retry
	}
	var retry, drop int
	for _, r := range retryOnly {
		if r {
			retry++
		} else {
			drop++
		}
	}
	metrics.NoteSequencerTxsRefused(retry, drop)
}

// proposalHoldBackActiveAtStart reports whether the sequencer's same-block
// hold-back (BlockProcessing.PredictContractCreatedAccountsExcluding) is on for
// every height: contract execution is enabled and
// consensus.contract_value_rules_height is 0.
func proposalHoldBackActiveAtStart(contractValueRulesHeight uint64, contractsEnabled bool) bool {
	return contractsEnabled && contractValueRulesHeight == 0
}

// WarnIfProposalHoldBackActive logs one WARN when this node serves proposal
// ingress (main calls it once, when ports.blockgen or ports.blockgrpc is set)
// and the same-block hold-back is active for every height because
// consensus.contract_value_rules_height is 0. Nothing is turned off here: the
// hold-back keeps a block that would halt the fleet out of a proposal, and
// only the fleet-wide height ends it.
func WarnIfProposalHoldBackActive(ctx context.Context) {
	h := settings.Get().Consensus.ContractValueRulesHeight
	if !proposalHoldBackActiveAtStart(h, execbridge.Enabled()) {
		return
	}
	if l := logger(); l != nil {
		l.Warn(ctx, "consensus.contract_value_rules_height is 0: the sequencer's same-block hold-back is active for every block. Contract transactions that depend on an earlier transaction of the same block (and later transactions of their sender) are held back for a later block (tx_refused with retry; counted in jmdn_sequencer_txs_refused_total). Set contract_value_rules_height fleet-wide (every node that applies blocks, one coordinated restart, a height not yet reached) to end it",
			ion.Uint64("contract_value_rules_height", h),
			ion.String("function", "Block.WarnIfProposalHoldBackActive"))
	}
}

// refusedTxJSON is one entry of the "refused_txs" list in a tx_refused answer.
type refusedTxJSON struct {
	Hash   string `json:"hash"`
	Reason string `json:"reason"`
	// Retry: the transaction depends on an earlier one in the same block and
	// is acceptable in a later block, so the orchestrator requeues it instead
	// of rejecting it.
	Retry bool `json:"retry,omitempty"`
}

func refusedTxsJSON(e *BlockProcessing.RefusedTxsError) []refusedTxJSON {
	out := make([]refusedTxJSON, 0, len(e.Txs))
	for _, t := range e.Txs {
		out = append(out, refusedTxJSON{Hash: t.Hash.Hex(), Reason: t.Reason, Retry: t.Retry})
	}
	return out
}
