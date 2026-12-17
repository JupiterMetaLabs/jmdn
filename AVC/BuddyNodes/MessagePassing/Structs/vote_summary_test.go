package Structs

import "testing"

// The summary is the same for the same vote set however the map iterates,
// and differs when any vote differs.
func TestSummarizeVotes(t *testing.T) {
	a := summarizeVotes(map[string]int8{"p1": 1, "p2": -1, "p3": 1}, 5)
	for i := 0; i < 20; i++ {
		b := summarizeVotes(map[string]int8{"p3": 1, "p1": 1, "p2": -1}, 5)
		if a != b {
			t.Fatalf("summary depends on map order: %+v vs %+v", a, b)
		}
	}
	if a.Votes != 3 || a.Expected != 5 || len(a.Hash) != 64 {
		t.Fatalf("summary %+v", a)
	}
	if c := summarizeVotes(map[string]int8{"p1": 1, "p2": 1, "p3": 1}, 5); c.Hash == a.Hash {
		t.Fatal("a changed vote must change the hash")
	}
}
