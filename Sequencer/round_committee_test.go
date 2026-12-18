package Sequencer

import (
	"errors"
	"testing"

	"gossipnode/config"
	"gossipnode/messaging"
)

// W2: the round's committee size is k(p) when the growing committee applies,
// and today's config.MaxMainPeers otherwise, or when it cannot be derived.
func TestRoundCommitteeSize(t *testing.T) {
	prevSize, prevActive, prevV2 := committeeSizeForBlock, growthActive, messaging.CommitteeV2Enabled
	t.Cleanup(func() {
		committeeSizeForBlock, growthActive, messaging.CommitteeV2Enabled = prevSize, prevActive, prevV2
		roundCommitteeSize.Store(0)
		roundGrowth.Store(false)
	})
	messaging.CommitteeV2Enabled = true
	committeeSizeForBlock = func(*config.ZKBlock) (int, error) { return 17, nil }

	growthActive = func(uint64) bool { return true }
	setRoundCommitteeSize(&config.ZKBlock{BlockNumber: 5000, Period: 10})
	if committeeSize() != 17 || !roundGrowth.Load() {
		t.Fatalf("growth active: size %d growth %v, want 17 and true", committeeSize(), roundGrowth.Load())
	}

	growthActive = func(uint64) bool { return false }
	setRoundCommitteeSize(&config.ZKBlock{BlockNumber: 10})
	if committeeSize() != config.MaxMainPeers || roundGrowth.Load() {
		t.Fatalf("below the growth height: size %d, want %d", committeeSize(), config.MaxMainPeers)
	}

	growthActive = func(uint64) bool { return true }
	committeeSizeForBlock = func(*config.ZKBlock) (int, error) { return 0, errors.New("no snapshot") }
	setRoundCommitteeSize(&config.ZKBlock{BlockNumber: 5000, Period: 10})
	if committeeSize() != config.MaxMainPeers || roundGrowth.Load() {
		t.Fatal("an underivable size must fall back to today's committee, not keep the previous round's")
	}
}
