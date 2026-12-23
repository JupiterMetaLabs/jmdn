package Service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/big"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"

	"gossipnode/DB_OPs"
	"gossipnode/DB_OPs/backend"
	"gossipnode/DB_OPs/logstore"
	"gossipnode/DB_OPs/thebegateway"
	"gossipnode/config/settings"
	"gossipnode/gETH/Facade/Service/Types"
	"gossipnode/metrics"
)

var (
	errBlockRead = errors.New("connection refused")
	errLogRead   = errors.New("badger: read failure")
)

// noBlocksReader has no block rows. Reads of blocks 7 and 555555 fail as a lost
// database connection does; every other height answers as Postgres does without a row.
// Any other read panics (nil embedded interface).
type noBlocksReader struct {
	thebegateway.ThebeReader
	tipReads atomic.Int64
}

func (r *noBlocksReader) GetBlock(_ context.Context, n uint64) (*thebegateway.BlockRecord, error) {
	if n == 7 || n == 555555 {
		return nil, errBlockRead
	}
	return nil, sql.ErrNoRows
}

func (r *noBlocksReader) GetLatestBlock(context.Context) (*thebegateway.BlockRecord, error) {
	r.tipReads.Add(1)
	return nil, errors.New("the tip must not be read from the database")
}

// failingKV fails every scan, as a broken log store does.
type failingKV struct{ logstore.KV }

func (failingKV) ScanPrefix([]byte, func(k, v []byte) error) error {
	return errLogRead
}

const requestErrorsChild = "JMDN_TEST_REQUEST_ERRORS_CHILD"

// TestRequestErrorLevels checks the level each failed read is really logged at.
// The calls go through the real service, DB_OPs, backend and logstore, so the
// error arrives wrapped as it is in production. The logger is one per process,
// so a child process makes the calls and the parent reads its output.
func TestRequestErrorLevels(t *testing.T) {
	if os.Getenv(requestErrorsChild) != "" {
		requestErrorCalls(t)
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestRequestErrorLevels$", "-test.v")
	cmd.Dir = t.TempDir()
	cmd.Env = append(os.Environ(), requestErrorsChild+"=1", "JMDN_LOGGING_LEVEL=debug",
		// The host's own logging settings must not change what is read here.
		"JMDN_LOGGING_CONSOLE_ENABLED=true", "JMDN_LOGGING_CONSOLE_FORMAT=systemd",
		"JMDN_LOGGING_FILE_ENABLED=false", "JMDN_LOGGING_OTEL_ENABLED=false")
	raw, err := cmd.CombinedOutput()
	out := string(raw)
	if err != nil {
		t.Fatalf("child: %v\n%s", err, out)
	}

	for _, tc := range []struct{ name, begin, end, want string }{
		{"tip unknown", "unknown", "above", "ERROR"},
		{"above the tip", "above", "next", "DEBUG"},
		{"next block", "next", "at", "DEBUG"},
		{"gap at the tip", "at", "below", "ERROR"},
		{"gap below the tip", "below", "readfail", "ERROR"},
		{"failed block read", "readfail", "readfailabove", "ERROR"},
		{"failed block read above the tip", "readfailabove", "logsrefused", "ERROR"},
		{"log query over the limits", "logsrefused", "logsfail", "DEBUG"},
		{"failed log read", "logsfail", "end", "ERROR"},
	} {
		if got := levelsBetween(t, out, tc.begin, tc.end); got != tc.want {
			t.Errorf("%s: logged at %q, want %q", tc.name, got, tc.want)
		}
	}
	if !strings.Contains(out, "tip reads from the database: 0\n") {
		t.Error("classifying a missing block read the tip from the database")
	}
}

// levelsBetween returns the levels of the BlockByNumber and GetLogs lines
// printed between two marks, joined by commas.
func levelsBetween(t *testing.T, out, begin, end string) string {
	t.Helper()
	_, rest, ok1 := strings.Cut(out, "mark:"+begin+"\n")
	part, _, ok2 := strings.Cut(rest, "mark:"+end+"\n")
	if !ok1 || !ok2 {
		t.Fatalf("marks %s..%s not found in:\n%s", begin, end, out)
	}
	var levels []string
	for _, m := range regexp.MustCompile(`(DEBUG|INFO|WARN|ERROR)\S*\t(?:BlockByNumber|GetLogs)`).FindAllStringSubmatch(part, -1) {
		levels = append(levels, m[1])
	}
	return strings.Join(levels, ",")
}

func requestErrorCalls(t *testing.T) {
	if _, err := settings.Load(); err != nil {
		t.Fatal(err)
	}
	r := &noBlocksReader{}
	DB_OPs.SetGlobalHandle(backend.NewComposite(backend.New(nil, r, logstore.New(failingKV{})), nil))
	s := &ServiceImpl{}
	ctx := context.Background()
	mark := func(name string) { _, _ = os.Stderr.WriteString("\nmark:" + name + "\n") }
	// want is the error the caller must still get, whatever level it is logged at.
	block := func(name string, n int64, want error) {
		mark(name)
		if _, err := s.BlockByNumber(ctx, big.NewInt(n), false); !errors.Is(err, want) {
			t.Errorf("%s: the caller got %v, want %v", name, err, want)
		}
	}
	logs := func(name string, to int64, want error) {
		mark(name)
		if _, err := s.GetLogs(ctx, Types.FilterQuery{FromBlock: big.NewInt(1), ToBlock: big.NewInt(to)}); !errors.Is(err, want) {
			t.Errorf("%s: the caller got %v, want %v", name, err, want)
		}
	}

	block("unknown", 980977, sql.ErrNoRows)
	metrics.NoteBlockHeight(100)
	block("above", 980977, sql.ErrNoRows)
	block("next", 101, sql.ErrNoRows)
	block("at", 100, sql.ErrNoRows)
	block("below", 50, sql.ErrNoRows)
	block("readfail", 7, errBlockRead)
	block("readfailabove", 555555, errBlockRead)
	span, _, _ := logstore.Limits()
	logs("logsrefused", int64(span)+1, logstore.ErrQueryUnbounded) //nolint:gosec // G115: the compiled-in default, a few thousand blocks.
	logs("logsfail", 2, errLogRead)
	mark("end")
	_, _ = os.Stderr.WriteString(fmt.Sprintf("tip reads from the database: %d\n", r.tipReads.Load()))
}

func TestLogQueryRefused(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{logstore.ErrQueryUnbounded, true},
		{logstore.ErrTooManyResults, true},
		{logstore.ErrScanBudgetExceeded, true},
		{errors.New("badger: read failure"), false},
		{context.DeadlineExceeded, false},
		{context.Canceled, false},
	} {
		if got := logQueryRefused(fmt.Errorf("GetLogs: %w", tc.err)); got != tc.want {
			t.Errorf("%v: %v, want %v", tc.err, got, tc.want)
		}
	}
}
