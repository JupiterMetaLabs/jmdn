package Sequencer

import (
	"testing"

	"gossipnode/config"
	"gossipnode/messaging"
	"gossipnode/metrics"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

// W2: jmdn_committee_seats follows the size of the sequencer's round.
func TestCommitteeSeatsGauge(t *testing.T) {
	prevSize, prevActive, prevV2 := committeeSizeForBlock, growthActive, messaging.CommitteeV2Enabled
	t.Cleanup(func() {
		committeeSizeForBlock, growthActive, messaging.CommitteeV2Enabled = prevSize, prevActive, prevV2
		roundCommitteeSize.Store(0)
		roundGrowth.Store(false)
		metrics.CommitteeSeats.Set(0)
	})
	messaging.CommitteeV2Enabled = true
	committeeSizeForBlock = func(*config.ZKBlock) (int, error) { return 27, nil }

	growthActive = func(uint64) bool { return true }
	setRoundCommitteeSize(&config.ZKBlock{BlockNumber: 5000, Period: 20})
	if got := testutil.ToFloat64(metrics.CommitteeSeats); got != 27 {
		t.Fatalf("seats %v, want 27", got)
	}
	growthActive = func(uint64) bool { return false }
	setRoundCommitteeSize(&config.ZKBlock{BlockNumber: 10})
	if got := testutil.ToFloat64(metrics.CommitteeSeats); got != float64(config.MaxMainPeers) {
		t.Fatalf("seats %v, want %d", got, config.MaxMainPeers)
	}
}
