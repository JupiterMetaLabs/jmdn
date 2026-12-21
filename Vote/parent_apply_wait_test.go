package Vote

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func withTip(t *testing.T, wait time.Duration, tip func() (uint64, error)) {
	t.Helper()
	pw, pp, lt := parentApplyWait, parentApplyPoll, localTipFn
	t.Cleanup(func() { parentApplyWait, parentApplyPoll, localTipFn = pw, pp, lt })
	parentApplyWait, parentApplyPoll, localTipFn = wait, 5*time.Millisecond, tip
}

func timed(f func()) time.Duration { s := time.Now(); f(); return time.Since(s) }

func TestWaitForParentApply_ReturnsOnceParentApplied(t *testing.T) {
	var tip atomic.Uint64
	tip.Store(8)
	withTip(t, 2*time.Second, func() (uint64, error) { return tip.Load(), nil })
	go func() { time.Sleep(60 * time.Millisecond); tip.Store(9) }()
	d := timed(func() { waitForParentApply(context.Background(), 10) })
	if d < 50*time.Millisecond || d > time.Second {
		t.Fatalf("should wait until the parent is applied (~60ms), waited %v", d)
	}
}

func TestWaitForParentApply_NoWaitWhenAlreadyContiguous(t *testing.T) {
	withTip(t, 2*time.Second, func() (uint64, error) { return 9, nil })
	if d := timed(func() { waitForParentApply(context.Background(), 10) }); d > 50*time.Millisecond {
		t.Fatalf("tip already at the parent: no wait, waited %v", d)
	}
}

func TestWaitForParentApply_NoWaitOnLargerGap(t *testing.T) {
	withTip(t, 2*time.Second, func() (uint64, error) { return 5, nil })
	if d := timed(func() { waitForParentApply(context.Background(), 10) }); d > 50*time.Millisecond {
		t.Fatalf("more than one block behind is a missed block: no wait, waited %v", d)
	}
}

func TestWaitForParentApply_NoWaitOnTipError(t *testing.T) {
	withTip(t, 2*time.Second, func() (uint64, error) { return 0, errors.New("db down") })
	if d := timed(func() { waitForParentApply(context.Background(), 10) }); d > 50*time.Millisecond {
		t.Fatalf("tip read error must return at once (guard fails closed), waited %v", d)
	}
}

func TestWaitForParentApply_BoundedWhenParentNeverArrives(t *testing.T) {
	withTip(t, 80*time.Millisecond, func() (uint64, error) { return 8, nil })
	d := timed(func() { waitForParentApply(context.Background(), 10) })
	if d < 70*time.Millisecond || d > 500*time.Millisecond {
		t.Fatalf("wait must be bounded by parentApplyWait (80ms), waited %v", d)
	}
}

func TestWaitForParentApply_DisabledAndLowHeights(t *testing.T) {
	withTip(t, 0, func() (uint64, error) { return 8, nil })
	if d := timed(func() { waitForParentApply(context.Background(), 10) }); d > 50*time.Millisecond {
		t.Fatalf("parentApplyWait 0 = off, waited %v", d)
	}
	withTip(t, time.Second, func() (uint64, error) { return 0, nil })
	if d := timed(func() { waitForParentApply(context.Background(), 1) }); d > 50*time.Millisecond {
		t.Fatalf("height 1 has no parent to wait for, waited %v", d)
	}
}
