package main

import (
	"os"
	"strings"
	"testing"
)

// hostConfigFile is the first place settings.Load looks for its config; a
// child running the real main would read it before its empty working dir.
const hostConfigFile = "/etc/jmdn/jmdn.yaml"

// childMainEnv returns the environment for a child that runs the real main:
// the parent's, without any JMDN_* or THEBE_* variable it may carry, plus
// extra. It skips the test on a host with a jmdn config file, which the child
// would load and which would decide what it does.
func childMainEnv(t *testing.T, extra ...string) []string {
	t.Helper()
	if _, err := os.Stat(hostConfigFile); err == nil {
		t.Skipf("%s exists on this host; settings.Load would read it in the child", hostConfigFile)
	}
	env := make([]string, 0, len(os.Environ())+len(extra))
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "JMDN_") || strings.HasPrefix(kv, "THEBE_") {
			continue
		}
		env = append(env, kv)
	}
	return append(env, extra...)
}
