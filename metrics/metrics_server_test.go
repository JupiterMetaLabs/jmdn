package metrics

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/JupiterMetaLabs/goroutine-orchestrator/manager/interfaces"
	"github.com/JupiterMetaLabs/ion"
)

// loggedError is one Error call on the metrics-server logger.
type loggedError struct {
	msg    string
	err    error
	fields []ion.Field
}

// captureLogger records the ERROR lines the metrics server writes.
type captureLogger struct {
	mu    sync.Mutex
	lines []loggedError
}

func (c *captureLogger) Error(_ context.Context, msg string, err error, fields ...ion.Field) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lines = append(c.lines, loggedError{msg: msg, err: err, fields: fields})
}

func (c *captureLogger) got() []loggedError {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]loggedError(nil), c.lines...)
}

// captureMetricsErrors points the metrics-server logger at a recorder for the test.
func captureMetricsErrors(t *testing.T) *captureLogger {
	t.Helper()
	c := &captureLogger{}
	prev := metricsErrLog
	metricsErrLog = func() errorLogger { return c }
	t.Cleanup(func() { metricsErrLog = prev })
	return c
}

func fieldString(fields []ion.Field, key string) (string, bool) {
	for _, f := range fields {
		if f.Key == key {
			return f.StringVal, true
		}
	}
	return "", false
}

// The port is held by another process (on the 2026-12-15 sequencer: an old
// prometheus on *:9090): StartMetricsServer must return the error and log one
// ERROR line naming the address, instead of dropping it in a goroutine.
func TestStartMetricsServer_PortHeld_LogsErrorWithAddress(t *testing.T) {
	held, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("hold a port: %v", err)
	}
	defer held.Close()
	addr := held.Addr().String()
	logs := captureMetricsErrors(t)

	err = StartMetricsServer(addr)
	if err == nil {
		t.Fatalf("StartMetricsServer(%s) on a held port returned nil", addr)
	}
	if !strings.Contains(err.Error(), addr) {
		t.Errorf("returned error %q does not name the address %s", err, addr)
	}

	lines := logs.got()
	if len(lines) != 1 {
		t.Fatalf("want exactly 1 ERROR line, got %d: %+v", len(lines), lines)
	}
	l := lines[0]
	if !strings.Contains(l.msg, "cannot listen") || !strings.Contains(l.msg, "/metrics is not served") {
		t.Errorf("message %q does not say the listener failed and /metrics is not served", l.msg)
	}
	if l.err == nil || !strings.Contains(l.err.Error(), "address already in use") {
		t.Errorf("logged error %v is not the bind error", l.err)
	}
	if got, ok := fieldString(l.fields, "addr"); !ok || got != addr {
		t.Errorf("addr field = %q (present %v), want %q", got, ok, addr)
	}
}

// Control: a free port is bound before StartMetricsServer returns, /metrics
// answers with jmdn's series, and nothing is logged.
func TestStartMetricsServer_FreePort_ServesWithoutError(t *testing.T) {
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("pick a port: %v", err)
	}
	addr := probe.Addr().String()
	if err := probe.Close(); err != nil {
		t.Fatalf("release the port: %v", err)
	}
	logs := captureMetricsErrors(t)

	if err := StartMetricsServer(addr); err != nil {
		t.Fatalf("StartMetricsServer(%s): %v", addr, err)
	}
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get("http://" + addr + "/metrics")
	if err != nil {
		t.Fatalf("GET /metrics right after StartMetricsServer returned: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read /metrics: %v", err)
	}
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "jmdn_build_info{") {
		t.Errorf("GET /metrics: status %d, jmdn_build_info present %v", resp.StatusCode, strings.Contains(string(body), "jmdn_build_info{"))
	}
	if lines := logs.got(); len(lines) != 0 {
		t.Errorf("unexpected ERROR lines: %+v", lines)
	}
}

// refusingGRO is a local goroutine manager whose Go refuses every goroutine.
type refusingGRO struct {
	interfaces.LocalGoroutineManagerInterface
}

func (refusingGRO) Go(string, func(ctx context.Context) error, ...interfaces.GoroutineOption) error {
	return errors.New("goroutine manager refused")
}

// The serving goroutine cannot be started: the bound listener must be closed
// (the port is free again), the error logged once with the address and
// returned, so main does not print the "Metrics available" banner.
func TestStartMetricsServer_ServeGoroutineRefused_ClosesListener(t *testing.T) {
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("pick a port: %v", err)
	}
	addr := probe.Addr().String()
	if err := probe.Close(); err != nil {
		t.Fatalf("release the port: %v", err)
	}
	prev := LocalGRO
	LocalGRO = refusingGRO{}
	t.Cleanup(func() { LocalGRO = prev })
	logs := captureMetricsErrors(t)

	if err := StartMetricsServer(addr); err == nil || !strings.Contains(err.Error(), "goroutine manager refused") {
		t.Fatalf("StartMetricsServer with a refusing goroutine manager: err = %v", err)
	}
	lines := logs.got()
	if len(lines) != 1 || !strings.Contains(lines[0].msg, "cannot start") {
		t.Fatalf("want one 'cannot start' ERROR line, got %+v", lines)
	}
	if got, ok := fieldString(lines[0].fields, "addr"); !ok || got != addr {
		t.Errorf("addr field = %q (present %v), want %q", got, ok, addr)
	}
	again, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("the listener was not closed: %s cannot be bound again: %v", addr, err)
	}
	_ = again.Close()
}

// The metrics goroutine manager cannot be created: the error is logged once
// with the address (the same ERROR line as a refused serving goroutine) and
// returned, nothing listens, and LocalGRO stays unset for a later attempt.
func TestStartMetricsServer_GROInitFails_LogsErrorWithAddress(t *testing.T) {
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("pick a port: %v", err)
	}
	addr := probe.Addr().String()
	if err := probe.Close(); err != nil {
		t.Fatalf("release the port: %v", err)
	}
	prevGRO, prevInit := LocalGRO, initMetricsGRO
	LocalGRO = nil
	initMetricsGRO = func(string) (interfaces.LocalGoroutineManagerInterface, error) {
		return nil, errors.New("goroutine manager unavailable")
	}
	t.Cleanup(func() { LocalGRO, initMetricsGRO = prevGRO, prevInit })
	logs := captureMetricsErrors(t)

	if err := StartMetricsServer(addr); err == nil || !strings.Contains(err.Error(), "goroutine manager unavailable") {
		t.Fatalf("StartMetricsServer with a failing goroutine manager: err = %v", err)
	}
	lines := logs.got()
	if len(lines) != 1 || !strings.Contains(lines[0].msg, "cannot start") {
		t.Fatalf("want one 'cannot start' ERROR line, got %+v", lines)
	}
	if got, ok := fieldString(lines[0].fields, "addr"); !ok || got != addr {
		t.Errorf("addr field = %q (present %v), want %q", got, ok, addr)
	}
	if LocalGRO != nil {
		t.Errorf("LocalGRO = %v after a failed initialisation, want nil", LocalGRO)
	}
	again, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("%s is held after a failed start: %v", addr, err)
	}
	_ = again.Close()
}
