package metrics

import "github.com/prometheus/client_golang/prometheus"

// Reasons for ContractFoldRevertsTotal. Fixed strings, so the label is bounded.
const (
	// ContractFoldRevertValueNotConserved: the execution's value deltas did not
	// sum to minus its recorded burn (config.ErrValueNotConserved). This points
	// at an accounting defect in the executor or the contract state DB, not at
	// the user: any increase deserves an alert.
	ContractFoldRevertValueNotConserved = "value_not_conserved"
	// ContractFoldRevertInsolvent: an account would end negative, normally a
	// sender that cannot pay value plus gas (config.ErrFoldInsolvent).
	ContractFoldRevertInsolvent = "insolvent"
	// ContractFoldRevertOther: any other fold failure (config.ErrFoldInvalidInput,
	// or an error of no known class).
	ContractFoldRevertOther = "other"
)

// ContractFoldRevertsTotal counts successful contract executions that block
// apply turned into a status-0 revert because their native value could not be
// settled (from consensus.contract_value_rules_height; below it the same
// failure fails the block instead). Counted when the reverted transaction is
// committed; a block rolled back after that and applied again counts it again.
// Every node that applies the block counts the same transactions, so the
// series rise together across nodes.
// All three reason series are created at init, so increase() and rate() see
// the 0 before the first revert (often the only one). docs/block-apply-halt.md.
var ContractFoldRevertsTotal = factory.NewCounterVec(prometheus.CounterOpts{
	Name: "jmdn_contract_fold_reverts_total",
	Help: "Contract transactions applied as a revert because their native value could not be settled, by reason",
}, []string{"reason"})

func init() {
	for _, reason := range []string{ContractFoldRevertValueNotConserved, ContractFoldRevertInsolvent, ContractFoldRevertOther} {
		ContractFoldRevertsTotal.WithLabelValues(reason)
	}
}
