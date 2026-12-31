package MessagePassing

import (
	"testing"
	"time"
)

func TestParseTestCommitReplyDelay(t *testing.T) {
	cases := map[string]time.Duration{
		"": 0, "junk": 0, "-5s": 0, "0s": 0, "30s": 30 * time.Second, "500ms": 500 * time.Millisecond, "10m": 60 * time.Second,
	}
	for in, want := range cases {
		if got := parseTestCommitReplyDelay(in); got != want {
			t.Errorf("parse(%q) = %v, want %v", in, got, want)
		}
	}
	if testCommitReplyDelay != 0 {
		t.Fatalf("hook active in tests (%v): %s must be unset", testCommitReplyDelay, testCommitReplyDelayEnv)
	}
}
