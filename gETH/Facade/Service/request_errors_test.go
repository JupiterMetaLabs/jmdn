package Service

import (
	"bytes"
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
	"time"

	"gossipnode/DB_OPs"
	"gossipnode/DB_OPs/backend"
	"gossipnode/DB_OPs/logstore"
	"gossipnode/DB_OPs/thebegateway"
	"gossipnode/config/settings"
	"gossipnode/gETH/Facade/Service/Types"
	"gossipnode/metrics"
	"gossipnode/txstatus"

	"github.com/JupiterMetaLabs/ThebeDB/pkg/kv"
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

// between returns the output printed between two marks.
func between(t *testing.T, out, begin, end string) string {
	t.Helper()
	_, rest, ok1 := strings.Cut(out, "mark:"+begin+"\n")
	part, _, ok2 := strings.Cut(rest, "mark:"+end+"\n")
	if !ok1 || !ok2 {
		t.Fatalf("marks %s..%s not found in:\n%s", begin, end, out)
	}
	return part
}

// levelsBetween returns the levels of the facade lines (BlockByNumber,
// BlockByHash, GetLogs, TxByHash, ReceiptByHash) printed between two marks,
// joined by commas.
func levelsBetween(t *testing.T, out, begin, end string) string {
	t.Helper()
	part := between(t, out, begin, end)
	var levels []string
	for _, m := range regexp.MustCompile(`(DEBUG|INFO|WARN|ERROR)\S*\t(?:BlockByNumber|BlockByHash|GetLogs|TxByHash|ReceiptByHash)`).FindAllStringSubmatch(part, -1) {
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

// Hashes the unknownHashReader answers for. Lower case: the status resolver
// lower-cases a hash before it reads the chain store.
const (
	txUnknownHash  = "0x00000000000000000000000000000000000000000000000000000000000000a1"
	txReadFailHash = "0x00000000000000000000000000000000000000000000000000000000000000a2"
	txNoBlockHash  = "0x00000000000000000000000000000000000000000000000000000000000000a3"
	txFlagFailHash = "0x00000000000000000000000000000000000000000000000000000000000000a4"
	txInFlightHash = "0x00000000000000000000000000000000000000000000000000000000000000a5"
	blkUnknownHash = "0x00000000000000000000000000000000000000000000000000000000000000b1"
	blkFailHash    = "0x00000000000000000000000000000000000000000000000000000000000000b2"
)

var (
	errTxRead      = errors.New("dial tcp 10.0.0.1:5432: connection refused")
	errFlagRead    = errors.New("badger: read failure")
	errMempoolDown = errors.New("mempool: connection reset")
	errChainStore  = errors.New("chain store: connection reset")
)

// unknownHashReader holds one transaction, txNoBlockHash, whose block (9) has
// no row. Reads of txReadFailHash and blkFailHash fail as a lost database
// connection does. Every other hash answers as Postgres does without a row.
// In-flight flags are read by the real thebeReader, over flagKV.
type unknownHashReader struct {
	thebegateway.ThebeReader
}

func newUnknownHashReader() unknownHashReader {
	return unknownHashReader{thebegateway.NewThebeReader(nil, flagKV{}, nil)}
}

func (unknownHashReader) GetTransaction(_ context.Context, h string) (*thebegateway.TransactionRecord, error) {
	switch h {
	case txReadFailHash:
		return nil, errTxRead
	case txNoBlockHash:
		return &thebegateway.TransactionRecord{TxHash: h, BlockNumber: 9}, nil
	}
	return nil, sql.ErrNoRows
}

func (unknownHashReader) GetBlock(context.Context, uint64) (*thebegateway.BlockRecord, error) {
	return nil, sql.ErrNoRows
}

func (unknownHashReader) GetBlockByHash(_ context.Context, h string) (*thebegateway.BlockRecord, error) {
	if h == blkFailHash {
		return nil, errBlockRead
	}
	return nil, sql.ErrNoRows
}

// flagKV is the KV store as Badger answers it: the in-flight flag of
// txInFlightHash is set, reading txFlagFailHash's fails, every other key is
// missing.
type flagKV struct{}

func (flagKV) Get(key []byte) ([]byte, error) {
	switch {
	case bytes.HasSuffix(key, []byte(txInFlightHash)):
		return []byte("-1"), nil
	case bytes.HasSuffix(key, []byte(txFlagFailHash)):
		return nil, errFlagRead
	}
	return nil, kv.ErrKeyNotFound
}
func (flagKV) PutWorm(_, _ []byte) error    { return nil }
func (flagKV) PutDerived(_, _ []byte) error { return nil }

// chainStub and mempoolStub stand in for the status resolver's chain store and
// mempool.
type chainStub struct{ err error }

func (c chainStub) IsMined(context.Context, string) (bool, error) { return false, c.err }

type mempoolStub struct{ err error }

func (m mempoolStub) Lookup(context.Context, string) (*txstatus.MempoolResult, error) {
	if m.err != nil {
		return nil, m.err
	}
	return &txstatus.MempoolResult{}, nil // conclusively absent
}

const nullResultsChild = "JMDN_TEST_NULL_RESULTS_CHILD"

// TestNullResultLevels checks the level an unknown hash and each failed hash
// lookup is really logged at, and that the caller's answer, and the error text
// a client can see, are the same as before. As in TestRequestErrorLevels, the
// calls go through the real service, DB_OPs, backend, reader (for the
// in-flight flag) and status resolver, in a child process.
func TestNullResultLevels(t *testing.T) {
	if os.Getenv(nullResultsChild) != "" {
		nullResultCalls(t)
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestNullResultLevels$", "-test.v")
	cmd.Dir = t.TempDir()
	cmd.Env = append(os.Environ(), nullResultsChild+"=1", "JMDN_LOGGING_LEVEL=debug",
		// The host's own logging settings must not change what is read here.
		"JMDN_LOGGING_CONSOLE_ENABLED=true", "JMDN_LOGGING_CONSOLE_FORMAT=systemd",
		"JMDN_LOGGING_FILE_ENABLED=false", "JMDN_LOGGING_OTEL_ENABLED=false")
	raw, err := cmd.CombinedOutput()
	out := string(raw)
	if err != nil {
		t.Fatalf("child: %v\n%s", err, out)
	}

	for _, tc := range []struct{ name, begin, end, want string }{
		{"unknown tx hash", "txunknown", "txreadfail", "DEBUG"},
		{"failed tx read", "txreadfail", "txnoblock", "ERROR"},
		{"tx whose block is missing", "txnoblock", "pendingunknown", "ERROR"},
		{"unknown tx hash, mempool says absent", "pendingunknown", "pendingmempoolfail", "DEBUG"},
		{"unknown tx hash, mempool did not answer", "pendingmempoolfail", "pendingratelimited", "WARN"},
		{"unknown tx hash, mempool lookup rate limited", "pendingratelimited", "pendingbreakeropen", "DEBUG"},
		{"unknown tx hash, mempool circuit breaker open", "pendingbreakeropen", "pendingchainfail", "DEBUG"},
		{"unknown tx hash, status lookup failed", "pendingchainfail", "pendingreadfail", "ERROR"},
		{"failed tx read, pending lookup on", "pendingreadfail", "pendingnoblock", "ERROR"},
		{"tx whose block is missing, pending lookup on", "pendingnoblock", "rcptunknown", "ERROR"},
		{"receipt of an unknown tx", "rcptunknown", "rcptinflight", "DEBUG"},
		{"receipt of a tx in flight", "rcptinflight", "rcptreadfail", "DEBUG"},
		{"receipt, failed tx read", "rcptreadfail", "rcptflagfail", "ERROR"},
		{"receipt, failed in-flight flag read", "rcptflagfail", "rcptnoblock", "ERROR"},
		{"receipt of a tx whose block is missing", "rcptnoblock", "blkunknown", "ERROR"},
		{"unknown block hash", "blkunknown", "blkfail", "DEBUG"},
		{"failed block read by hash", "blkfail", "end", "ERROR"},
	} {
		if got := levelsBetween(t, out, tc.begin, tc.end); got != tc.want {
			t.Errorf("%s: logged at %q, want %q", tc.name, got, tc.want)
		}
	}
	for _, tc := range []struct{ begin, end, want string }{
		{"pendingmempoolfail", "pendingratelimited", "mempool lookup failed: " + errMempoolDown.Error()},
		{"pendingratelimited", "pendingbreakeropen", "status lookup rate limit exceeded"},
		{"pendingbreakeropen", "pendingchainfail", "mempool lookup circuit breaker is open"},
	} {
		if !strings.Contains(between(t, out, tc.begin, tc.end), tc.want) {
			t.Errorf("%s: the inconclusive lookup line does not say why (%q)", tc.begin, tc.want)
		}
	}
}

func nullResultCalls(t *testing.T) {
	if _, err := settings.Load(); err != nil {
		t.Fatal(err)
	}
	DB_OPs.SetGlobalHandle(backend.NewComposite(backend.New(nil, newUnknownHashReader(), logstore.New(failingKV{})), nil))
	s := &ServiceImpl{}
	ctx := context.Background()
	mark := func(name string) { _, _ = os.Stderr.WriteString("\nmark:" + name + "\n") }
	// want is the error the caller must still get (nil: the answer is null),
	// whatever level it is logged at.
	tx := func(name, hash string, want error) error {
		mark(name)
		got, err := s.TxByHash(ctx, hash)
		if got != nil || !errorIs(err, want) {
			t.Errorf("%s: the caller got (%v, %v), want (nil, %v)", name, got, err, want)
		}
		return err
	}
	receipt := func(name, hash string, want error) {
		mark(name)
		got, err := s.ReceiptByHash(ctx, hash)
		if got != nil || !errorIs(err, want) {
			t.Errorf("%s: the caller got (%v, %v), want (nil, %v)", name, got, err, want)
		}
	}
	block := func(name, hash string, want error) {
		mark(name)
		if got, err := s.BlockByHash(ctx, hash, false); got != nil || !errors.Is(err, want) {
			t.Errorf("%s: the caller got (%v, %v), want (nil, %v)", name, got, err, want)
		}
	}
	resolver := func(chain txstatus.ChainStore, mempool txstatus.MempoolLookup, cfg txstatus.Config) {
		SetTxStatusResolver(txstatus.NewResolver(txstatus.Deps{Chain: chain, Mempool: mempool, Config: cfg}))
	}

	// tx_status.pending_tx_by_hash off (the default): the caller gets the error.
	err := tx("txunknown", txUnknownHash, sql.ErrNoRows)
	// The text a client can see is unchanged: the Block API puts this in its
	// 404 body, and JSON-RPC maps its "no rows" to "not found".
	if want := "GetTransactionBlock: tx not found: backend.GetTransaction(" + txUnknownHash + "): sql: no rows in result set"; err == nil || err.Error() != want {
		t.Errorf("TxByHash error text %q, want %q", err, want)
	}
	tx("txreadfail", txReadFailHash, errTxRead)
	tx("txnoblock", txNoBlockHash, sql.ErrNoRows)

	// On: every miss is answered null.
	SetPendingTxByHashEnabled(true)
	resolver(chainStub{}, mempoolStub{}, txstatus.Config{})
	tx("pendingunknown", txUnknownHash, nil)
	resolver(chainStub{}, mempoolStub{err: errMempoolDown}, txstatus.Config{})
	tx("pendingmempoolfail", txUnknownHash, nil)
	// One token, refilled about once a day: the lookup before the mark takes it.
	resolver(chainStub{}, mempoolStub{}, txstatus.Config{RateLimitPerSec: 1e-5, RateLimitBurst: 1})
	if _, err := s.TxStatus(ctx, txUnknownHash); err != nil {
		t.Fatal(err)
	}
	tx("pendingratelimited", txUnknownHash, nil)
	// The lookup before the mark fails and opens the breaker for an hour.
	// While it is open no lookup is sent, so no line per request above DEBUG.
	resolver(chainStub{}, mempoolStub{err: errMempoolDown}, txstatus.Config{BreakerFailureThreshold: 1, BreakerCooldown: time.Hour})
	if _, err := s.TxStatus(ctx, txUnknownHash); err != nil {
		t.Fatal(err)
	}
	tx("pendingbreakeropen", txUnknownHash, nil)
	resolver(chainStub{err: errChainStore}, mempoolStub{}, txstatus.Config{})
	tx("pendingchainfail", txUnknownHash, nil)
	resolver(chainStub{}, mempoolStub{}, txstatus.Config{})
	tx("pendingreadfail", txReadFailHash, nil)
	tx("pendingnoblock", txNoBlockHash, nil)
	SetPendingTxByHashEnabled(false)
	SetTxStatusResolver(nil)

	receipt("rcptunknown", txUnknownHash, nil)
	receipt("rcptinflight", txInFlightHash, nil)
	receipt("rcptreadfail", txReadFailHash, nil)
	receipt("rcptflagfail", txFlagFailHash, nil)
	receipt("rcptnoblock", txNoBlockHash, sql.ErrNoRows)
	block("blkunknown", blkUnknownHash, sql.ErrNoRows)
	block("blkfail", blkFailHash, errBlockRead)
	mark("end")

	// GetReceiptByHash's text for an unknown transaction is unchanged too.
	if _, err := DB_OPs.GetReceiptByHash(nil, txUnknownHash); !errors.Is(err, DB_OPs.ErrTxNotFound) || err.Error() != "transaction not found" {
		t.Errorf("GetReceiptByHash error %q, want \"transaction not found\" wrapping ErrTxNotFound", err)
	}
}

// errorIs is errors.Is, with a nil want meaning no error.
func errorIs(err, want error) bool {
	if want == nil {
		return err == nil
	}
	return errors.Is(err, want)
}

func TestTxUnknown(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"unknown hash", fmt.Errorf("GetTransactionBlock: %w: %w", DB_OPs.ErrTxNotFound, sql.ErrNoRows), true},
		{"failed read", fmt.Errorf("GetTransactionBlock: tx not found: %w", errTxRead), false},
		{"block missing", fmt.Errorf("GetZKBlockByNumber(9): %w", sql.ErrNoRows), false},
		{"deadline", context.DeadlineExceeded, false},
	} {
		if got := txUnknown(tc.err); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestReceiptTxUnknown(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{DB_OPs.ErrTxNotFound, true},
		{fmt.Errorf("%w: %w", DB_OPs.ErrTxLookupFailed, errTxRead), false},
		{fmt.Errorf("%w: in-flight flag: %w", DB_OPs.ErrTxLookupFailed, errFlagRead), false},
		{fmt.Errorf("failed to get block for receipt generation: %w", sql.ErrNoRows), false},
		// Look-alikes of the texts that are not the sentinel are faults.
		{errors.New("transaction not found"), false},
		{errors.New("tx not found"), false},
	} {
		if got := receiptTxUnknown(tc.err); got != tc.want {
			t.Errorf("%v: %v, want %v", tc.err, got, tc.want)
		}
	}
}
