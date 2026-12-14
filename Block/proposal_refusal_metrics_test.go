package Block

import (
	"context"
	"errors"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"gossipnode/messaging/BlockProcessing"
	"gossipnode/metrics"
)

func refusedCounts() (retry, refused float64) {
	return testutil.ToFloat64(metrics.SequencerTxsRefusedTotal.WithLabelValues(metrics.SequencerTxRefusedRetry)),
		testutil.ToFloat64(metrics.SequencerTxsRefusedTotal.WithLabelValues(metrics.SequencerTxRefusedRefused))
}

// A refused proposal adds each refused tx once to
// jmdn_sequencer_txs_refused_total, by kind; every attempt counts again.
func TestStampProposal_CountsRefusedTxsByKind(t *testing.T) {
	blk := readsSenderRefusalBlock(t)
	for attempt := 1; attempt <= 2; attempt++ {
		r0, f0 := refusedCounts()
		var rerr *BlockProcessing.RefusedTxsError
		if err := stampProposalAccountNonces(context.Background(), blk); !errors.As(err, &rerr) {
			t.Fatalf("attempt %d: want refusals, got %v", attempt, err)
		}
		r1, f1 := refusedCounts()
		if r1-r0 != 1 || f1-f0 != 1 {
			t.Fatalf("attempt %d: retry +%v refused +%v, want +1 each (%+v)", attempt, r1-r0, f1-f0, rerr.Txs)
		}
	}
}

// countRefusedTxs counts a hash listed twice once; refused for good wins over
// retry.
func TestCountRefusedTxs_DistinctTxs(t *testing.T) {
	a, b, c := common.Hash{0xa}, common.Hash{0xb}, common.Hash{0xc}
	r0, f0 := refusedCounts()
	countRefusedTxs([]BlockProcessing.RefusedTx{
		{Hash: a, Retry: true}, {Hash: a, Retry: true}, // one retry
		{Hash: b, Retry: true}, {Hash: b}, // one refused
		{Hash: c}, // one refused
	})
	r1, f1 := refusedCounts()
	if r1-r0 != 1 || f1-f0 != 2 {
		t.Fatalf("retry +%v refused +%v, want +1 and +2", r1-r0, f1-f0)
	}
}

func TestProposalHoldBackActiveAtStart(t *testing.T) {
	for _, c := range []struct {
		h       uint64
		enabled bool
		want    bool
	}{{0, true, true}, {0, false, false}, {100, true, false}, {100, false, false}} {
		if got := proposalHoldBackActiveAtStart(c.h, c.enabled); got != c.want {
			t.Errorf("height %d contracts %v: got %v want %v", c.h, c.enabled, got, c.want)
		}
	}
}
