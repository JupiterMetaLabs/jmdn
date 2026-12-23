package messaging

// Vote-trigger send settings (AVC paper W3; "consensus under 5 s" design
// doc-W1 item 1.5). Defaults are today's: a 5 s dial bound per target, and
// waiting for every send.

import (
	"context"
	"time"

	"gossipnode/config/settings"

	"github.com/JupiterMetaLabs/ion"
)

// voteTriggerStreamTimeout is consensus.vote_trigger_dial_timeout (default 5 s): the bound on opening the stream to each vote-trigger target.
func voteTriggerStreamTimeout() time.Duration {
	if settings.IsLoaded() {
		if d := settings.Get().Consensus.VoteTriggerDialTimeout; d > 0 {
			return d
		}
	}
	return 5 * time.Second
}

// voteTriggerDialAsync is consensus.vote_trigger_dial_async (a variable so
// tests can switch it).
var voteTriggerDialAsync = func() bool {
	return settings.IsLoaded() && settings.Get().Consensus.VoteTriggerDialAsync
}

// voteTriggerQuorumReturn is consensus.reuse_round_setup: return from the
// trigger once 2/3 of the sends succeeded.
func voteTriggerQuorumReturn() bool {
	return settings.IsLoaded() && settings.Get().Consensus.ReuseRoundSetup
}

// waitSendQuorum reads one result per send from done (true = delivered) and
// returns as soon as ceil(2n/3) sends succeeded, or once all n have finished.
// ok is the number delivered so far; all reports whether every send finished.
func waitSendQuorum(done <-chan bool, n int) (ok int, all bool) {
	need := (2*n + 2) / 3
	for finished := 0; finished < n; finished++ {
		if <-done {
			ok++
		}
		if ok >= need && finished+1 < n {
			return ok, false
		}
	}
	return ok, true
}

// startTriggerSend starts one vote-trigger send through spawn and, if it
// cannot be started (spawn returns an error: the goroutine never runs),
// reports that send as failed on done itself. Every target thus reports
// exactly one result, so waitSendQuorum, which waits for n results, can never
// block on a send that never ran.
func startTriggerSend(done chan<- bool, spawn func() error) {
	if err := spawn(); err != nil {
		broadcastLogger().Warn(context.Background(), "Vote trigger send could not be started; counted as failed",
			ion.Err(err))
		done <- false
	}
}
