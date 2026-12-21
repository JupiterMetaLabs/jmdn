package Sequencer

import (
	"context"
	"testing"

	"gossipnode/config"
	"gossipnode/messaging"
)

func TestRetryPendingTimeout_NoneIsNoop(t *testing.T) {
	RetryPendingTimeout(987654) // must not panic or block
}

func TestRetryPendingTimeout_ConsumesAndSkipsWhenPeriodMoved(t *testing.T) {
	const h = 987655
	t.Cleanup(func() { messaging.DefaultProposerPeriods.ForgetThrough(h) })
	if !messaging.DefaultProposerPeriods.AdvanceWithTimeoutCertificate(h, 1) {
		t.Skip("period cap at this height is 0 in this config")
	}
	// The height is already past period 0: run must report done without any
	// network call (consensus is nil, so a call would panic).
	r := &timeoutRetry{block: config.ZKBlock{BlockNumber: h, Period: 0}}
	if !r.run(context.Background()) {
		t.Fatal("run must report done when the period already moved")
	}
	timeoutRetryMu.Lock()
	timeoutRetries[h] = r
	timeoutRetryMu.Unlock()
	RetryPendingTimeout(h)
	timeoutRetryMu.Lock()
	_, still := timeoutRetries[h]
	timeoutRetryMu.Unlock()
	if still {
		t.Fatal("the next proposal must take the pending retry over")
	}
}
