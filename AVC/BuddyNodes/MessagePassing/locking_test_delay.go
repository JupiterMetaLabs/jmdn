package MessagePassing

import (
	"log"
	"os"
	"time"
)

// LOCAL TEST HOOK, not a setting. JMDN_TEST_COMMIT_REPLY_DELAY (a Go duration,
// e.g. "30s") makes this member hold every signed COMMIT answer that long
// before replying, so a local Docker test can reproduce one slow, in-sync
// committee member at the sequencer's COMMIT step. Unset, unparsable or <= 0
// means no delay; it is capped at 60 s. Never set it on a real network.
const testCommitReplyDelayEnv = "JMDN_TEST_COMMIT_REPLY_DELAY"

var testCommitReplyDelay = parseTestCommitReplyDelay(os.Getenv(testCommitReplyDelayEnv))

func parseTestCommitReplyDelay(v string) time.Duration {
	if v == "" {
		return 0
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		return 0
	}
	if d > 60*time.Second {
		d = 60 * time.Second
	}
	return d
}

func init() {
	if testCommitReplyDelay > 0 {
		log.Printf("WARNING: %s=%s is set: this member delays every COMMIT answer (local test hook only)", testCommitReplyDelayEnv, testCommitReplyDelay)
	}
}

// holdCommitReplyForTest sleeps for the test delay (no-op when unset).
func holdCommitReplyForTest() {
	if testCommitReplyDelay > 0 {
		time.Sleep(testCommitReplyDelay)
	}
}
