package metrics

import "github.com/prometheus/client_golang/prometheus"

// Kinds for SequencerTxsRefusedTotal. Fixed strings, so the label is bounded.
const (
	// SequencerTxRefusedRetry: held back for a later block ("retry": true in
	// refused_txs). Below consensus.contract_value_rules_height (and while it
	// is 0) the sequencer holds back a contract tx that reads state an earlier
	// tx of the same block writes or calls code created earlier in the block,
	// and every later tx of a held sender.
	SequencerTxRefusedRetry = "retry"
	// SequencerTxRefusedRefused: refused for good (no retry): a tx that breaks
	// the gas rules from consensus.tx_gas_rules_height, or, below
	// contract_value_rules_height, a contract tx that destroys a contract with
	// itself as beneficiary.
	SequencerTxRefusedRefused = "refused"
)

// SequencerTxsRefusedTotal counts the transactions the sequencer kept out of a
// proposal (the refused_txs of a 422 tx_refused answer, or gRPC
// FailedPrecondition tx_refused/tx_retry), by kind. Each transaction is counted
// once per refused proposal attempt; the orchestrator re-proposes a requeued
// retry tx in a later block, and if it is held back again it is counted again.
// Only proposal ingress increments it (the block-generation HTTP and gRPC
// servers), so it stays 0 on nodes that do not produce blocks. Both series are
// created at init so rate() sees a 0 before the first refusal. docs/metrics.md.
var SequencerTxsRefusedTotal = factory.NewCounterVec(prometheus.CounterOpts{
	Name: "jmdn_sequencer_txs_refused_total",
	Help: "Transactions the sequencer kept out of a proposal, by kind: retry (held back for a later block) or refused (dropped for good); counted once per refused proposal attempt",
}, []string{"kind"})

// Resolved once, so a refusal costs two atomic adds and no label lookup.
var (
	sequencerTxsRetry   = SequencerTxsRefusedTotal.WithLabelValues(SequencerTxRefusedRetry)
	sequencerTxsRefused = SequencerTxsRefusedTotal.WithLabelValues(SequencerTxRefusedRefused)
)

// NoteSequencerTxsRefused adds retry and refused to jmdn_sequencer_txs_refused_total.
// Called once per refused proposal attempt, with the number of distinct
// transactions of each kind.
func NoteSequencerTxsRefused(retry, refused int) {
	if retry > 0 {
		sequencerTxsRetry.Add(float64(retry))
	}
	if refused > 0 {
		sequencerTxsRefused.Add(float64(refused))
	}
}
