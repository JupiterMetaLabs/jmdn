package messaging

import (
	"errors"
	"testing"
	"time"
)

func feed(results ...bool) <-chan bool {
	ch := make(chan bool, len(results))
	for _, r := range results {
		ch <- r
	}
	return ch
}

// W3: the trigger returns as soon as ceil(2n/3) sends succeeded, and waits for
// every send otherwise.
func TestWaitSendQuorum(t *testing.T) {
	for _, tc := range []struct {
		name    string
		n       int
		results []bool
		wantOK  int
		wantAll bool
	}{
		{"7 targets, first 5 succeed: stop at 5", 7, []bool{true, true, true, true, true}, 5, false},
		{"7 targets, failures first", 7, []bool{false, false, true, true, true, true, true}, 5, true},
		{"7 targets, quorum never reached", 7, []bool{true, false, true, false, true, false, true}, 4, true},
		{"3 targets: need 2", 3, []bool{true, true}, 2, false},
		{"1 target: wait for it", 1, []bool{true}, 1, true},
	} {
		ok, all := waitSendQuorum(feed(tc.results...), tc.n)
		if ok != tc.wantOK || all != tc.wantAll {
			t.Errorf("%s: got ok=%d all=%v, want ok=%d all=%v", tc.name, ok, all, tc.wantOK, tc.wantAll)
		}
	}
}

// Defaults: today's 5 s stream bound, and waiting for every send.
func TestVoteTriggerSettingsDefaults(t *testing.T) {
	if got := voteTriggerStreamTimeout(); got != 5*time.Second {
		t.Fatalf("voteTriggerStreamTimeout() = %v, want 5s", got)
	}
	if voteTriggerQuorumReturn() {
		t.Fatal("quorum return must be off by default")
	}
}

// Review: a send whose goroutine cannot be started is reported as failed, so
// the 2/3 wait gets one result per target and returns instead of blocking
// forever. n = 3: two sends fail to start, one is delivered.
func TestStartTriggerSend_SpawnFailureNeverHangs(t *testing.T) {
	done := make(chan bool, 3)
	fail := func() error { return errors.New("local manager not found") }
	startTriggerSend(done, fail)
	startTriggerSend(done, fail)
	startTriggerSend(done, func() error { done <- true; return nil }) // spawned and delivered

	result := make(chan [2]int, 1)
	go func() {
		ok, all := waitSendQuorum(done, 3)
		allN := 0
		if all {
			allN = 1
		}
		result <- [2]int{ok, allN}
	}()
	select {
	case r := <-result:
		if r[0] != 1 || r[1] != 1 {
			t.Fatalf("ok=%d all=%d, want 1 delivered and all 3 finished", r[0], r[1])
		}
	case <-time.After(2 * time.Second):
		t.Fatal("waitSendQuorum blocked: a failed spawn must still report a result")
	}
}
