package config

import "testing"

// vote_wait_enough: enough = n - min(⌈n × pct / 100⌉, ⌊(n-1)/3⌋).
func TestEnoughVoters(t *testing.T) {
	for _, c := range []struct{ n, pct, want int }{
		{0, 10, 0}, {-1, 10, 0},
		{1, 10, 1}, {3, 10, 3}, {4, 10, 3}, {9, 10, 8}, {10, 10, 9},
		{14, 10, 12}, {29, 10, 26}, {49, 10, 44}, {99, 10, 89},
		{14, 0, 14}, {14, -5, 14}, // off: wait for every voter
		{14, 5, 13}, {29, 5, 27},
		{14, 50, 10}, {29, 90, 20}, // capped at f = ⌊(n-1)/3⌋
	} {
		if got := EnoughVoters(c.n, c.pct); got != c.want {
			t.Errorf("EnoughVoters(%d, %d%%) = %d, want %d", c.n, c.pct, got, c.want)
		}
	}
}
