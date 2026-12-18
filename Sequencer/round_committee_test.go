package Sequencer

import (
	"errors"
	"testing"

	"gossipnode/config"
	"gossipnode/messaging"
)

// Under committee v2 the round's size is its committee draw's (k(p) with the
// growing committee, or min(N, max_validators) - e.g. 13 for the paper's
// sweep); without v2, or when it cannot be derived, config.MaxMainPeers.
func TestRoundCommitteeSize(t *testing.T) {
	prevSize, prevV2 := committeeSizeForBlock, messaging.CommitteeV2Enabled
	t.Cleanup(func() {
		committeeSizeForBlock, messaging.CommitteeV2Enabled = prevSize, prevV2
		roundCommitteeSize.Store(0)
		roundGrowth.Store(false)
	})
	messaging.CommitteeV2Enabled = true
	committeeSizeForBlock = func(*config.ZKBlock) (int, error) { return 17, nil }

	setRoundCommitteeSize(&config.ZKBlock{BlockNumber: 5000, Period: 10})
	if committeeSize() != 17 || !roundGrowth.Load() {
		t.Fatalf("committee v2: size %d from-draw %v, want 17 and true", committeeSize(), roundGrowth.Load())
	}

	// A fixed committee of 13 (max_validators = 13, growth off) is seated whole.
	committeeSizeForBlock = func(*config.ZKBlock) (int, error) { return 13, nil }
	setRoundCommitteeSize(&config.ZKBlock{BlockNumber: 10})
	if committeeSize() != 13 {
		t.Fatalf("fixed k = 13: size %d, want 13", committeeSize())
	}

	messaging.CommitteeV2Enabled = false
	setRoundCommitteeSize(&config.ZKBlock{BlockNumber: 10})
	if committeeSize() != config.MaxMainPeers || roundGrowth.Load() {
		t.Fatalf("without committee v2: size %d, want %d", committeeSize(), config.MaxMainPeers)
	}

	messaging.CommitteeV2Enabled = true
	committeeSizeForBlock = func(*config.ZKBlock) (int, error) { return 0, errors.New("no snapshot") }
	setRoundCommitteeSize(&config.ZKBlock{BlockNumber: 5000, Period: 10})
	if committeeSize() != config.MaxMainPeers || roundGrowth.Load() {
		t.Fatal("an underivable size must fall back to today's committee, not keep the previous round's")
	}
}
