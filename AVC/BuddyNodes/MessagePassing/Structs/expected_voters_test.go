package Structs

import "testing"

func TestExpectedVotersExcludesSequencer(t *testing.T) {
	pool := map[string]string{"seq": "k0", "v1": "k1", "v2": "k2"}
	cases := []struct {
		name, seq string
		want      int
	}{
		{"sequencer in pool", "seq", 2},
		{"sequencer not in pool", "other", 3},
		{"sequencer unknown", "", 3},
	}
	for _, c := range cases {
		if got := expectedVoters(pool, c.seq); got != c.want {
			t.Errorf("%s: expectedVoters = %d, want %d", c.name, got, c.want)
		}
	}
	if got := expectedVoters(map[string]string{"": "k"}, ""); got != 1 {
		t.Errorf("empty sequencer must not match an empty key: got %d, want 1", got)
	}
}
