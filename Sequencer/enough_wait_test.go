package Sequencer

import (
	"testing"
	"time"
)

// vote_wait_enough off: only every expected vote ends the wait early (today).
func TestEnoughWait_Off(t *testing.T) {
	w := &enoughWait{on: false, grace: 500 * time.Millisecond, missingPct: 10}
	t0 := time.Unix(1000, 0)
	if end, _ := w.done(t0.Add(10*time.Second), 13, 14); end {
		t.Fatal("off: 13 of 14 must not end the wait")
	}
	if end, why := w.done(t0, 14, 14); !end || why != "all" {
		t.Fatalf("all 14 in: got %v %q, want true all", end, why)
	}
	if end, _ := w.done(t0, 0, 0); end {
		t.Fatal("no expected voters must never end the wait")
	}
}

// vote_wait_enough on, 10% missing, 14 voters: 12 votes held 500 ms end the
// wait; 11 never do.
func TestEnoughWait_On(t *testing.T) {
	w := &enoughWait{on: true, grace: 500 * time.Millisecond, missingPct: 10}
	t0 := time.Unix(1000, 0)
	if end, _ := w.done(t0, 11, 14); end {
		t.Fatal("11 of 14 is below enough (12)")
	}
	if end, _ := w.done(t0.Add(time.Second), 11, 14); end {
		t.Fatal("11 of 14 must not end the wait however long")
	}
	if end, _ := w.done(t0.Add(2*time.Second), 12, 14); end {
		t.Fatal("enough just reached: must wait the grace first")
	}
	if end, _ := w.done(t0.Add(2*time.Second+400*time.Millisecond), 13, 14); end {
		t.Fatal("grace not over yet")
	}
	if end, why := w.done(t0.Add(2*time.Second+500*time.Millisecond), 13, 14); !end || why != "enough" {
		t.Fatalf("grace over: got %v %q, want true enough", end, why)
	}
	w2 := &enoughWait{on: true, grace: 500 * time.Millisecond, missingPct: 10}
	if end, why := w2.done(t0, 14, 14); !end || why != "all" {
		t.Fatalf("all in ends at once, no grace: got %v %q", end, why)
	}
	// 0% missing allowed: behaves like off (every voter needed).
	w3 := &enoughWait{on: true, grace: 0, missingPct: 0}
	if end, _ := w3.done(t0.Add(time.Minute), 13, 14); end {
		t.Fatal("0%: 13 of 14 must not end the wait")
	}
}
