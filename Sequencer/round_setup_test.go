package Sequencer

import (
	"sync/atomic"
	"testing"
	"time"
)

// W3: the late-response wait stops once every asked peer is counted, and
// never waits past its bound.
func TestWaitForCount(t *testing.T) {
	var n atomic.Int32
	go func() { time.Sleep(20 * time.Millisecond); n.Store(3) }()
	start := time.Now()
	waitForCount(func() int { return int(n.Load()) }, 3, 500*time.Millisecond, 2*time.Millisecond)
	if took := time.Since(start); took > 300*time.Millisecond {
		t.Fatalf("waited %v after the count was reached", took)
	}
	start = time.Now()
	waitForCount(func() int { return 0 }, 1, 30*time.Millisecond, 2*time.Millisecond)
	if took := time.Since(start); took < 30*time.Millisecond {
		t.Fatalf("returned after %v, before the bound", took)
	}
	if reuseRoundSetup() {
		t.Fatal("reuse_round_setup must be off by default")
	}
}
