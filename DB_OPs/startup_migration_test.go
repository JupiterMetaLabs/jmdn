package DB_OPs

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/lib/pq"
	"github.com/lib/pq/pqerror"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"gossipnode/DB_OPs/thebeprofile"
	"gossipnode/metrics"
)

func lockTimeoutErr() error {
	return &pq.Error{Code: pqerror.LockNotAvailable, Message: "canceling statement due to lock timeout",
		Where: "SQL statement \"LOCK TABLE blocks IN ACCESS EXCLUSIVE MODE\"\nPL/pgSQL function inline_code_block line 12 at EXECUTE"}
}

// thebedb.New wraps the migration error with %w ("thebedb: profile migration:
// %w"); the hint must see through that.
func TestStartupMigrationHint_LockTimeout(t *testing.T) {
	err := fmt.Errorf("thebedb: profile migration: %w", lockTimeoutErr())
	hint := StartupMigrationHint(err)
	for _, want := range []string{"startup schema migration", "55P03", "rolled back", "applied no schema change",
		"LOCK TABLE blocks IN ACCESS EXCLUSIVE MODE", "PL/pgSQL function inline_code_block line 12 at EXECUTE",
		"pg_locks", "left(a.query, 120)", "NOT LIKE '%" + startupMigrationMarker + "%'", "a.pid <> pg_backend_pid()",
		"to prevent wraparound", "retries on its own", "DB-TASK-POOLS.md"} {
		if !strings.Contains(hint, want) {
			t.Errorf("hint lacks %q: %s", want, hint)
		}
	}
	if strings.Contains(hint, "\n") {
		t.Errorf("hint spans lines (the Where newline must be folded): %q", hint)
	}
	if strings.Contains(hint, "start jmdn again") {
		t.Errorf("hint still tells the operator to restart jmdn; it retries on its own: %s", hint)
	}
}

// A 55P03 from another ThebeDB init step (only possible with a lock_timeout
// set for the role or database) must not be reported as the migration's.
func TestStartupMigrationHint_LockTimeoutOutsideMigration(t *testing.T) {
	err := fmt.Errorf("thebedb: schema init: %w", lockTimeoutErr())
	hint := StartupMigrationHint(err)
	if hint == "" {
		t.Fatal("no hint for a lock timeout outside the migration")
	}
	if strings.Contains(hint, "rolled back as a whole") || strings.Contains(hint, "applied no schema change") {
		t.Errorf("hint claims the migration rolled back for a non-migration error: %s", hint)
	}
	for _, want := range []string{"other than the schema migration", "SHOW lock_timeout", "pg_locks"} {
		if !strings.Contains(hint, want) {
			t.Errorf("hint lacks %q: %s", want, hint)
		}
	}
}

func TestStartupMigrationHint_Deadlock(t *testing.T) {
	err := fmt.Errorf("thebedb: profile migration: %w", &pq.Error{Code: pqerror.TRDeadlockDetected, Message: "deadlock detected"})
	hint := StartupMigrationHint(err)
	if !strings.Contains(hint, "40P01") || !strings.Contains(hint, "rolled back") {
		t.Fatalf("deadlock hint = %q", hint)
	}
}

func TestStartupMigrationHint_OtherErrors(t *testing.T) {
	for name, err := range map[string]error{
		"nil":            nil,
		"plain":          errors.New("thebedb: sql engine unreachable"),
		"other sqlstate": fmt.Errorf("thebedb: profile migration: %w", &pq.Error{Code: pqerror.UndefinedTable}),
		"query canceled": fmt.Errorf("thebedb: profile migration: %w", &pq.Error{Code: pqerror.QueryCanceled}),
	} {
		if hint := StartupMigrationHint(err); hint != "" {
			t.Errorf("%s: want no hint, got %q", name, hint)
		}
	}
}

// The hint leaves jmdn's own migration session out by a line of the
// migration's header, which Postgres shows at the start of the query text.
func TestStartupMigrationMarkerIsInMigrationHeader(t *testing.T) {
	m := thebeprofile.NewJMDNProfile().GetMigration()
	i := strings.Index(m, startupMigrationMarker)
	if i < 0 {
		t.Fatalf("migration does not contain %q; update startupMigrationMarker", startupMigrationMarker)
	}
	// track_activity_query_size defaults to 1024 bytes.
	if i+len(startupMigrationMarker) > 1024 {
		t.Fatalf("marker ends at byte %d, past the 1024 bytes pg_stat_activity keeps by default", i+len(startupMigrationMarker))
	}
}

// The up-front LOCK block raises the index-build error in both of its table
// loops, with the text the hint recognises.
func TestStartupIndexBuildMsgIsInMigration(t *testing.T) {
	m := thebeprofile.NewJMDNProfile().GetMigration()
	if n := strings.Count(m, "RAISE EXCEPTION '"+startupIndexBuildMsg+" "); n != 2 {
		t.Fatalf("migration raises %q %d times, want 2 (once per table loop of the LOCK block); update startupIndexBuildMsg", startupIndexBuildMsg, n)
	}
}

// The 55P03 the migration raises when an index build runs on one of its
// tables gets its own hint: let the build finish, do not end it.
func TestStartupMigrationHint_IndexBuild(t *testing.T) {
	err := fmt.Errorf("thebedb: profile migration: %w", &pq.Error{Code: pqerror.LockNotAvailable,
		Message: startupIndexBuildMsg + " accounts (pid 4242); not waiting for its lock",
		Where:   "PL/pgSQL function inline_code_block line 12 at RAISE"})
	hint := StartupMigrationHint(err)
	for _, want := range []string{"55P03", "index build is running", "table accounts (pid 4242)", "rolled back", "applied no schema change",
		"deadlock", "pg_stat_progress_create_index", "Do not cancel or terminate the build", "retries on its own", "DB-TASK-POOLS.md",
		"at RAISE"} {
		if !strings.Contains(hint, want) {
			t.Errorf("hint lacks %q: %s", want, hint)
		}
	}
	if strings.Contains(hint, "timed out") || strings.Contains(hint, "pg_terminate_backend") {
		t.Errorf("index-build hint reads like a lock timeout or suggests ending a session: %s", hint)
	}
	// Retried like any other lock conflict.
	if _, ok := isStartupLockConflict(err); !ok {
		t.Fatal("index-build error is not treated as a lock conflict, so it would not be retried")
	}
}

func TestStartupRetryDelay(t *testing.T) {
	want := []time.Duration{10 * time.Second, 20 * time.Second, 40 * time.Second, 60 * time.Second, 60 * time.Second, 60 * time.Second}
	for i, w := range want {
		if got := StartupRetryDelay(i + 1); got != w {
			t.Errorf("StartupRetryDelay(%d) = %s, want %s", i+1, got, w)
		}
	}
	if got := StartupRetryDelay(1000); got != 60*time.Second {
		t.Errorf("StartupRetryDelay(1000) = %s, want 60s", got)
	}
}

func noDelay(int) time.Duration { return time.Millisecond }

// Lock failures (55P03, 40P01) are retried with the delay schedule and a
// warning each time; the first success ends it.
func TestRetryOnStartupLockConflict_RetriesLockErrors(t *testing.T) {
	errs := []error{
		fmt.Errorf("thebedb: profile migration: %w", lockTimeoutErr()),
		fmt.Errorf("thebedb: profile migration: %w", &pq.Error{Code: pqerror.TRDeadlockDetected}),
		fmt.Errorf("thebedb: profile migration: %w", lockTimeoutErr()),
	}
	calls := 0
	var retries []StartupLockRetry
	var delays []int
	got, err := RetryOnStartupLockConflict(context.Background(),
		func(n int) time.Duration { delays = append(delays, n); return time.Millisecond },
		func() (string, error) {
			calls++
			if calls <= len(errs) {
				return "", errs[calls-1]
			}
			return "db", nil
		},
		nil,
		func(r StartupLockRetry) { retries = append(retries, r) })
	if err != nil || got != "db" {
		t.Fatalf("got (%q, %v), want (\"db\", nil)", got, err)
	}
	if calls != 4 || len(retries) != 3 {
		t.Fatalf("calls=%d retries=%d, want 4 and 3", calls, len(retries))
	}
	for i, r := range retries {
		if r.Attempt != i+1 || r.Hint == "" || !errors.Is(r.Err, errs[i]) || r.Wait != time.Millisecond {
			t.Errorf("retry %d = %+v", i, r)
		}
	}
	if fmt.Sprint(delays) != "[1 2 3]" {
		t.Errorf("delay called with %v, want [1 2 3]", delays)
	}
}

// Any other error ends it at once, unchanged (thebedb.ErrDiverged must still
// reach main's errors.Is check).
func TestRetryOnStartupLockConflict_OtherErrorsReturnAtOnce(t *testing.T) {
	sentinel := errors.New("diverged")
	for name, e := range map[string]error{
		"plain":          fmt.Errorf("thebedb: %w", sentinel),
		"other sqlstate": fmt.Errorf("thebedb: profile migration: %w: %w", sentinel, &pq.Error{Code: pqerror.UndefinedTable}),
	} {
		calls := 0
		_, err := RetryOnStartupLockConflict(context.Background(), noDelay,
			func() (int, error) { calls++; return 0, e },
			func(context.Context) string { t.Errorf("%s: holders called", name); return "" },
			func(StartupLockRetry) { t.Errorf("%s: onRetry called", name) })
		if calls != 1 || !errors.Is(err, sentinel) {
			t.Errorf("%s: calls=%d err=%v, want one call and the error unchanged", name, calls, err)
		}
	}
}

// A stop during the wait ends it with the last error and the context's.
func TestRetryOnStartupLockConflict_ContextEndsWait(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lockErr := fmt.Errorf("thebedb: profile migration: %w", lockTimeoutErr())
	calls := 0
	start := time.Now()
	_, err := RetryOnStartupLockConflict(ctx, func(int) time.Duration { return time.Hour },
		func() (int, error) { calls++; return 0, lockErr },
		nil,
		func(StartupLockRetry) { cancel() })
	if calls != 1 || !errors.Is(err, context.Canceled) || !errors.Is(err, lockErr) {
		t.Fatalf("calls=%d err=%v, want one call and an error wrapping both the lock error and context.Canceled", calls, err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatalf("the wait did not end with the context (%s)", time.Since(start))
	}
}

// From the startupStuckAttempts-th failure in a row on, a retry is Stuck (main
// logs it at ERROR); before it, it is not. Each failure asks holders once and
// carries its answer; the gauge counts the failures and goes back to 0 on
// success.
func TestRetryOnStartupLockConflict_EscalatesAfterN(t *testing.T) {
	defer func(n int) { startupStuckAttempts = n }(startupStuckAttempts)
	startupStuckAttempts = 3
	lockErr := fmt.Errorf("thebedb: profile migration: %w", lockTimeoutErr())
	calls, holderCalls := 0, 0
	var retries []StartupLockRetry
	var gauge []float64
	_, err := RetryOnStartupLockConflict(context.Background(), noDelay,
		func() (int, error) {
			calls++
			if calls <= 4 {
				return 0, lockErr
			}
			return 1, nil
		},
		func(ctx context.Context) string {
			holderCalls++
			if ctx == nil {
				t.Error("holders got a nil context")
			}
			return fmt.Sprintf(`pid=%d app="explorer"`, holderCalls)
		},
		func(r StartupLockRetry) {
			retries = append(retries, r)
			gauge = append(gauge, testutil.ToFloat64(metrics.StartupDBLockFailuresGauge))
		})
	if err != nil {
		t.Fatal(err)
	}
	if len(retries) != 4 || holderCalls != 4 {
		t.Fatalf("retries=%d holder calls=%d, want 4 and 4", len(retries), holderCalls)
	}
	for i, r := range retries {
		wantStuck := r.Attempt >= 3
		if r.Stuck != wantStuck {
			t.Errorf("attempt %d: Stuck=%v, want %v", r.Attempt, r.Stuck, wantStuck)
		}
		if want := fmt.Sprintf(`pid=%d app="explorer"`, i+1); r.Holders != want || !strings.Contains(r.Message(), want) {
			t.Errorf("attempt %d: Holders=%q message=%q, want %q in both", r.Attempt, r.Holders, r.Message(), want)
		}
		if got := strings.HasPrefix(r.Message(), "startup stuck for "); got != wantStuck {
			t.Errorf("attempt %d: message %q, want the stuck prefix %v", r.Attempt, r.Message(), wantStuck)
		}
		if gauge[i] != float64(r.Attempt) {
			t.Errorf("attempt %d: gauge %v during the retry", r.Attempt, gauge[i])
		}
		if i > 0 && r.Elapsed < retries[i-1].Elapsed {
			t.Errorf("attempt %d: Elapsed went back (%s < %s)", r.Attempt, r.Elapsed, retries[i-1].Elapsed)
		}
	}
	if v := testutil.ToFloat64(metrics.StartupDBLockFailuresGauge); v != 0 {
		t.Errorf("gauge after success = %v, want 0", v)
	}
}

// The default threshold is 5 failures in a row (documented in
// docs/audit/DB-TASK-POOLS.md and docs/metrics.md).
func TestStartupStuckAttemptsDefault(t *testing.T) {
	if startupStuckAttempts != 5 {
		t.Fatalf("startupStuckAttempts = %d, want 5 (update the docs if this changes)", startupStuckAttempts)
	}
}

func TestStartupLockRetryMessage_NoHolders(t *testing.T) {
	m := StartupLockRetry{Attempt: 2, Wait: 20 * time.Second, Err: errors.New("pq: canceling statement due to lock timeout")}.Message()
	for _, want := range []string{"db init attempt 2 failed on a table lock, retrying in 20s", "lock timeout", "none found now"} {
		if !strings.Contains(m, want) {
			t.Errorf("message lacks %q: %s", want, m)
		}
	}
}

// The holders query must name the same tables, with the same split between
// ACCESS EXCLUSIVE and SHARE, as the migration's up-front LOCK block.
func TestStartupLockHoldersTablesMatchMigration(t *testing.T) {
	mig := thebeprofile.NewJMDNProfile().GetMigration()
	quote := func(ts []string) string { return "ARRAY['" + strings.Join(ts, "', '") + "']" }
	for _, want := range []string{
		quote(startupLockExclusiveTables) + " LOOP",
		quote(startupLockShareTables) + " LOOP",
	} {
		if !strings.Contains(mig, want) {
			t.Errorf("migration lacks %s", want)
		}
	}
	if !strings.Contains(mig, "ACCESS EXCLUSIVE MODE', rel)") || !strings.Contains(mig, "IN SHARE MODE', rel)") {
		t.Error("migration lock modes changed; update startupLockHoldersQuery's conflict filter")
	}
}
