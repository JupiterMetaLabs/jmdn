package config

import "testing"

// The schedule from the W2 design, at N = 15, 30 and 100.
func TestGrowingCommitteeSize(t *testing.T) {
	for _, c := range []struct {
		n      int
		period uint64
		want   int
	}{
		{15, 0, 7}, {15, 9, 7}, {15, 10, 9}, {15, 20, 11}, {15, 30, 13}, {15, 40, 15}, {15, 1000, 15},
		{30, 0, 7}, {30, 10, 10}, {30, 20, 13}, {30, 30, 16}, {30, 40, 19}, {30, 50, 22}, {30, 80, 30}, {30, 99, 30},
		{100, 0, 7}, {100, 10, 17}, {100, 20, 27}, {100, 30, 37}, {100, 40, 47}, {100, 50, 57}, {100, 90, 97}, {100, 100, 100},
		{5, 0, 5}, // pool smaller than 7: the whole pool
		{100, 1 << 20, 100}, {100, ^uint64(0), 100},
		{0, 10, 0},
	} {
		if got := GrowingCommitteeSize(7, c.n, c.period); got != c.want {
			t.Errorf("N=%d p=%d: k=%d, want %d", c.n, c.period, got, c.want)
		}
	}
}
