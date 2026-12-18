package Sequencer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"

	"gossipnode/config"
	"gossipnode/internal/roundtiming"
	"gossipnode/metrics"

	"github.com/ethereum/go-ethereum/common"
)

type timeoutErr struct{}

func (timeoutErr) Error() string   { return "i/o deadline reached" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

// W1: a read that hit its deadline is a timeout, anything else an error.
func TestReadOutcome(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{os.ErrDeadlineExceeded, metrics.ResultTimeout},
		{fmt.Errorf("read: %w", os.ErrDeadlineExceeded), metrics.ResultTimeout},
		{context.DeadlineExceeded, metrics.ResultTimeout},
		{timeoutErr{}, metrics.ResultTimeout},
		{errors.New("stream reset"), metrics.ResultError},
	} {
		if got := readOutcome(tc.err); got != tc.want {
			t.Errorf("readOutcome(%v) = %q, want %q", tc.err, got, tc.want)
		}
	}
}

// The first specific failure reason sticks for IfUnset; failReasonOr falls
// back to the default when none was recorded.
func TestFailReason(t *testing.T) {
	c := &Consensus{}
	if got := c.failReasonOr(metrics.ReasonNoQuorum); got != metrics.ReasonNoQuorum {
		t.Fatalf("default: %q", got)
	}
	c.setFailReason(metrics.ReasonNoPrepareCertificate)
	c.setFailReasonIfUnset(metrics.ReasonNoResults)
	if got := c.failReasonOr(metrics.ReasonNoQuorum); got != metrics.ReasonNoPrepareCertificate {
		t.Fatalf("IfUnset overwrote an earlier reason: %q", got)
	}
	c.setFailReason(metrics.ReasonInvalidSignatures)
	if got := c.failReasonOr(metrics.ReasonNoQuorum); got != metrics.ReasonInvalidSignatures {
		t.Fatalf("setFailReason: %q", got)
	}
}

// finishRound ends the round once; a Consensus without timing is a no-op.
func TestFinishRound_Once(t *testing.T) {
	(&Consensus{}).finishRound(context.Background(), metrics.OutcomeFailed, metrics.ReasonSetupFailed)

	c := &Consensus{}
	c.beginRoundTiming(&config.ZKBlock{BlockNumber: 7, BlockHash: common.HexToHash("0x77")})
	hash := common.HexToHash("0x77").Hex()
	if roundtiming.Lookup(hash) == nil {
		t.Fatal("the round must be registered by block hash")
	}
	c.finishRound(context.Background(), metrics.OutcomeFailed, metrics.ReasonSetupFailed)
	if roundtiming.Lookup(hash) != nil {
		t.Fatal("finishRound must remove the round")
	}
	if _, ok := c.timing.Finish(metrics.OutcomeCertified, metrics.ReasonNone); ok {
		t.Fatal("the round was already finished")
	}
}
