package metrics

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

// Every reason series exists at 0 before the first revert, so an alert on
// increase() fires on the first one.
func TestContractFoldRevertsTotal_SeriesExistAtZero(t *testing.T) {
	if n := testutil.CollectAndCount(ContractFoldRevertsTotal); n < 3 {
		t.Fatalf("%d series, want all 3 reasons created at init", n)
	}
	for _, reason := range []string{ContractFoldRevertValueNotConserved, ContractFoldRevertInsolvent, ContractFoldRevertOther} {
		if v := testutil.ToFloat64(ContractFoldRevertsTotal.WithLabelValues(reason)); v != 0 {
			t.Fatalf("reason %q = %v before any revert, want 0", reason, v)
		}
	}
}
