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

// The -geth and -smart deprecation warnings go through the logger, which is up
// before the flags are applied: with the systemd console format each is a
// WARN line with the journal's warning priority prefix. The child runs the
// real main in an empty directory; an invalid network.environment makes it
// exit at a later boot check, after the flags are applied.
func TestMainLogsDeprecatedFlagWarnings(t *testing.T) {
	if args, ok := os.LookupEnv(mainChild); ok {
		os.Args = append([]string{"jmdn"}, strings.Fields(args)...)
		main()
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestMainLogsDeprecatedFlagWarnings$")
	cmd.Dir = t.TempDir()
	cmd.Env = append(os.Environ(), mainChild+"=-geth 15054 -smart 15056", "JMDN_LOGGING_CONSOLE_FORMAT=systemd", "JMDN_NETWORK_ENVIRONMENT=not-a-network")
	raw, err := cmd.CombinedOutput()
	out := string(raw)
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Fatalf("got %v, want exit 1 at the environment check\n%s", err, out)
	}
	if !strings.Contains(out, "Refusing to start: network.environment") {
		t.Fatalf("child stopped before the environment check\n%s", out)
	}
	for _, flag := range []string{"-geth", "-smart"} {
		found := false
		for _, line := range strings.Split(out, "\n") {
			if strings.HasPrefix(line, "<4>WARN") && strings.Contains(line, flag+" is ignored") {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("no logged WARN line for %s\n%s", flag, out)
		}
	}
}
