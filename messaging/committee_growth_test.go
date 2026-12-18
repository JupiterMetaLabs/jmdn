package messaging

import (
	"errors"
	"testing"

	"gossipnode/config"

	"github.com/ethereum/go-ethereum/common"
)

// W2 growing committee: from the activation height the committee of period p
// has k(p) = min(N, 7 + floor(p/10) * ceil(N/10)) members, and the
// certificate quorum is ceil(2k/3) of that committee; below it nothing
// changes.
func TestCommitteeGrowth_SizeAndQuorum(t *testing.T) {
	wireEligibility(t, 100)
	enableV2(t)
	prev := committeeGrowthFromHeight
	t.Cleanup(func() { committeeGrowthFromHeight = prev })
	committeeGrowthFromHeight = func() uint64 { return 4000 }

	base, err := SelectCommittee(round(3999, 10)) // below activation: unchanged
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		period uint64
		k, q   int
	}{{0, 7, 5}, {9, 7, 5}, {10, 17, 12}, {20, 27, 18}, {40, 47, 32}, {100, 100, 67}} {
		seated, err := SelectCommittee(round(4000, c.period))
		if err != nil {
			t.Fatal(err)
		}
		if len(seated) != c.k {
			t.Fatalf("p=%d: %d seated, want %d", c.period, len(seated), c.k)
		}
		if q := ByzantineQuorum(len(seated)); q != c.q {
			t.Fatalf("p=%d: quorum %d, want %d", c.period, q, c.q)
		}
	}
	if len(base) != 7 {
		t.Fatalf("below the activation height the committee must stay at 7, got %d", len(base))
	}
	// Every node draws the same committee for a round.
	a, _ := SelectCommittee(round(4001, 10))
	b, _ := SelectCommittee(round(4001, 10))
	for i := range a {
		if a[i].PeerID != b[i].PeerID {
			t.Fatal("the same round must seat the same members")
		}
	}
}

// The member hook reports the round's committee size under committee v2:
// min(N, max_validators) below the growth height, k(p) from it; 0 (keep
// today's size) without committee v2.
func TestMemberCommitteeSize(t *testing.T) {
	wireEligibility(t, 100)
	enableV2(t)
	prev := committeeGrowthFromHeight
	t.Cleanup(func() { committeeGrowthFromHeight = prev })
	committeeGrowthFromHeight = func() uint64 { return 4000 }

	if n, err := memberCommitteeSize(blockAt(3999, 10)); err != nil || n != committeeSizeLimit() {
		t.Fatalf("below the growth height: %d %v, want max_validators %d", n, err, committeeSizeLimit())
	}
	if n, err := memberCommitteeSize(blockAt(4000, 10)); err != nil || n != 17 {
		t.Fatalf("p=10 at N=100: %d %v, want 17", n, err)
	}
	CommitteeV2Enabled = false
	if n, err := memberCommitteeSize(blockAt(4000, 10)); err != nil || n != 0 {
		t.Fatalf("without committee v2: %d %v, want 0", n, err)
	}
}

func blockAt(height, period uint64) *config.ZKBlock {
	return &config.ZKBlock{BlockNumber: height, Period: period, PrevHash: common.BytesToHash([]byte("parent-hash"))}
}

// W2: the vote trigger keeps the whole k(p) committee, not the first 7.
func TestVoteTriggerBuddyLimit(t *testing.T) {
	prevV2 := CommitteeV2Enabled
	t.Cleanup(func() { CommitteeV2Enabled = prevV2 })
	CommitteeV2Enabled = false
	if got := voteTriggerBuddyLimit(&config.ZKBlock{BlockNumber: 100, Period: 20}, 27); got != config.MaxMainPeers {
		t.Fatalf("without committee v2: %d, want %d", got, config.MaxMainPeers)
	}
	if got := voteTriggerBuddyLimit(nil, 27); got != config.MaxMainPeers {
		t.Fatalf("no block: %d", got)
	}
	CommitteeV2Enabled = true
	prevSize := voteTriggerCommitteeSize
	t.Cleanup(func() { voteTriggerCommitteeSize = prevSize })
	voteTriggerCommitteeSize = func(*config.ZKBlock) (int, error) { return 17, nil }
	if got := voteTriggerBuddyLimit(&config.ZKBlock{BlockNumber: 100, Period: 10}, 27); got != 17 {
		t.Fatalf("under committee v2 the limit is the round size: %d, want 17", got)
	}
	voteTriggerCommitteeSize = func(*config.ZKBlock) (int, error) { return 0, errors.New("no snapshot") }
	if got := voteTriggerBuddyLimit(&config.ZKBlock{BlockNumber: 100, Period: 20}, 27); got != 27 {
		t.Fatalf("under committee v2 without a derivable size the whole list is kept: %d", got)
	}
}
