package locking

import "testing"

// TestCommitteeQuorum_PinsSharedFormula pins Committee.Quorum() to ceil(2n/3),
// the fleet-shared supermajority that AVC/BFT/bft.QuorumThreshold also
// computes. internal/locking is a leaf package and keeps its own copy of the
// formula; this guards against it drifting from the shared one. The expected
// values match bft.QuorumThreshold's documented examples (13->9, 10->7,
// 12->8, 7->5, 5->4, 6->4, 4->3). (#9)
func TestCommitteeQuorum_PinsSharedFormula(t *testing.T) {
	// ceil(2n/3) computed independently of the implementation under test.
	wantCeil2n3 := func(n int) int { return (2*n + 2) / 3 }

	for n := 0; n <= 64; n++ {
		members := make(map[string][]byte, n)
		for i := 0; i < n; i++ {
			members[string(rune('a'+i%26))+string(rune('0'+i/26))] = []byte{byte(i)}
		}
		c := Committee{Members: members}
		if got, want := c.Quorum(), wantCeil2n3(n); got != want {
			t.Fatalf("Quorum() for n=%d = %d, want ceil(2n/3)=%d", n, got, want)
		}
	}

	// Spot-check the documented bft.QuorumThreshold examples explicitly.
	for _, tc := range []struct{ n, want int }{
		{13, 9}, {10, 7}, {12, 8}, {7, 5}, {5, 4}, {6, 4}, {4, 3}, {1, 1},
	} {
		members := make(map[string][]byte, tc.n)
		for i := 0; i < tc.n; i++ {
			members[string(rune('A'+i))] = []byte{byte(i)}
		}
		if got := (Committee{Members: members}).Quorum(); got != tc.want {
			t.Fatalf("Quorum() for n=%d = %d, want %d", tc.n, got, tc.want)
		}
	}
}
