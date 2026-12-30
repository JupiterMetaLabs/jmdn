package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const smartMainChild = "JMDN_TEST_SMART_MAIN_CHILD"

// The standalone server must stop when settings.Load refuses the operator's
// jmdn.yaml, as jmdn does, instead of serving on the compiled defaults (another
// database path, chain id and port than the file sets). Each case runs the
// real main in a child process, in a directory holding only that jmdn.yaml.
func TestMainRefusesARefusedConfigFile(t *testing.T) {
	if _, ok := os.LookupEnv(smartMainChild); ok {
		os.Args = []string{"smartcontract"}
		main()
		return
	}
	if _, err := os.Stat("/etc/jmdn/jmdn.yaml"); err == nil {
		t.Skip("/etc/jmdn/jmdn.yaml exists on this host; settings.Load would read it in the child")
	}
	for _, tc := range []struct{ name, yaml string }{
		{"setting twice in letter case", "consensus:\n  committee_epoch_blocks: 20\nConsensus:\n  committee_epoch_seconds: 300\n"},
		{"removed switch turned on", "consensus:\n  legacy_follow:\n    enabled: true\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "jmdn.yaml"), []byte(tc.yaml), 0o600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestMainRefusesARefusedConfigFile$")
			cmd.Dir = dir
			env := []string{smartMainChild + "=1"}
			for _, kv := range os.Environ() {
				if !strings.HasPrefix(kv, "JMDN_") && !strings.HasPrefix(kv, "THEBE_") {
					env = append(env, kv)
				}
			}
			cmd.Env = env
			raw, err := cmd.CombinedOutput()
			out := string(raw)
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 1 {
				t.Fatalf("got %v, want exit 1\n%s", err, out)
			}
			if !strings.Contains(out, "Failed to load configuration:") {
				t.Fatalf("output does not name the refused configuration\n%s", out)
			}
			if strings.Contains(out, "Starting SmartContract gRPC server") {
				t.Fatalf("server started after the refusal\n%s", out)
			}
		})
	}
}
