package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// A removed key left at its old off value must not stop jmdn, and the warning
// Load returns for it must reach the log once the logger is up. The child runs
// the real main in an empty directory; an invalid network.environment makes it
// exit at a later boot check, after the warning is logged.
func TestMainLogsRemovedRewardSplitOffWarning(t *testing.T) {
	if args, ok := os.LookupEnv(mainChild); ok {
		os.Args = append([]string{"jmdn"}, strings.Fields(args)...)
		main()
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestMainLogsRemovedRewardSplitOffWarning$")
	cmd.Dir = t.TempDir()
	cmd.Env = append(os.Environ(), mainChild+"=", "JMDN_CONSENSUS_REWARD_SPLIT_ENABLED=false", "JMDN_NETWORK_ENVIRONMENT=not-a-network")
	raw, err := cmd.CombinedOutput()
	out := string(raw)
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Fatalf("got %v, want exit 1 at the environment check\n%s", err, out)
	}
	if !strings.Contains(out, "Refusing to start: network.environment") {
		t.Fatalf("child stopped before the environment check\n%s", out)
	}
	if !strings.Contains(out, "consensus.reward_split_enabled is removed and ignored") || !strings.Contains(out, "consensus.reward_split_from_height") {
		t.Fatalf("warning for the removed key not logged\n%s", out)
	}
}
