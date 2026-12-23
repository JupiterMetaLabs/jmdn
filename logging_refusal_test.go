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

const mainChild = "JMDN_TEST_MAIN_CHILD"

// main must refuse invalid logging settings with exit 1 and a message, for a
// node start and for -cmd: without its check the first logger call panics. Each
// case runs the real main in a child process, in an empty directory.
func TestMainRefusesInvalidLoggingSettings(t *testing.T) {
	if args, ok := os.LookupEnv(mainChild); ok {
		os.Args = append([]string{"jmdn"}, strings.Fields(args)...)
		main()
		return
	}
	for _, tc := range []struct{ name, args, env, want string }{
		{"node start", "", "JMDN_LOGGING_LEVEL=verbose", `logging.level="verbose"`},
		{"admin command", "-cmd listpeers", "JMDN_LOGGING_LEVEL=verbose", `logging.level="verbose"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestMainRefusesInvalidLoggingSettings$")
			cmd.Dir = t.TempDir()
			cmd.Env = append(os.Environ(), mainChild+"="+tc.args, tc.env)
			raw, err := cmd.CombinedOutput()
			out := string(raw)
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 1 {
				t.Fatalf("got %v, want exit 1\n%s", err, out)
			}
			// Nothing may run after the refusal, so it is the last line printed.
			lines := strings.Split(strings.TrimSpace(out), "\n")
			last := lines[len(lines)-1]
			if !strings.HasPrefix(last, "Refusing to start: invalid logging settings") || !strings.Contains(last, tc.want) {
				t.Fatalf("last line %q, want the refusal naming %s\n%s", last, tc.want, out)
			}
		})
	}
}
