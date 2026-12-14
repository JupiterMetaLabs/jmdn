// MODULE: DB_OPs/startup_migration.go
// PURPOSE: Keeps a node from exiting when its startup schema migration cannot
// get a table lock. The migration (thebeprofile.GetMigration) runs as one
// implicit transaction under SET LOCAL lock_timeout and takes its table locks
// first, so a session holding a lock on a jmdn table makes it fail with
// SQLSTATE 55P03 (or 40P01 on a deadlock) before it builds anything, and the
// whole migration rolls back. It also fails at once with 55P03, without
// waiting, when an index build (CREATE INDEX CONCURRENTLY, REINDEX) is running
// on one of its tables: waiting would deadlock with the build and Postgres
// would cancel it. RetryOnStartupLockConflict runs the ThebeDB startup again
// in the same process after a backoff, and StartupMigrationHint says what
// happened and how to find the session holding the lock or the index build.
//
// It retries in-process rather than exiting for systemd to restart: in docker
// mode the unit's ExecStopPost runs `docker compose stop` on every exit,
// which stops Postgres and ends every session, including the one holding the
// lock (a pg_dump, an operator's CREATE INDEX CONCURRENTLY, which then leaves
// an INVALID index behind). This protects them only while jmdn keeps running:
// a deploy tool that restarts or rolls back a node that has not finished
// booting (jmdt-ops' boot gate) still runs ExecStopPost; see
// docs/audit/DB-TASK-POOLS.md, Rollout.

package DB_OPs

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lib/pq"
	"github.com/lib/pq/pqerror"
)

// startupMigrationMarker is a line of the migration's header comment
// (thebeprofile/schema.go). Postgres keeps the start of a running query's
// text in pg_stat_activity.query, so the hint's diagnostic query uses it to
// leave jmdn's own migration session out of the list of lock holders.
const startupMigrationMarker = "JMDN PostgreSQL Projection Schema"

// thebeMigrationErrPrefix is how thebedb.New wraps a profile migration error
// ("thebedb: profile migration: %w", ThebeDB v0.2.0 thebedb.go). Other init
// steps (InitSchema, the divergence reads) use other prefixes.
const thebeMigrationErrPrefix = "thebedb: profile migration:"

// startupIndexBuildMsg starts the error the migration's up-front LOCK block
// raises (SQLSTATE 55P03) when an index build is running on a table it is
// about to lock (thebeprofile/schema.go, 0b). StartupMigrationHint uses it to
// give that case its own hint.
const startupIndexBuildMsg = "jmdn migration: a CREATE INDEX (or REINDEX) is in progress on table"

// isStartupLockConflict reports whether err is a lock timeout (55P03) or a
// deadlock (40P01) reported by Postgres.
func isStartupLockConflict(err error) (*pq.Error, bool) {
	var pqErr *pq.Error
	if !errors.As(err, &pqErr) {
		return nil, false
	}
	return pqErr, pqErr.Code == pqerror.LockNotAvailable || pqErr.Code == pqerror.TRDeadlockDetected
}

// StartupMigrationHint returns an operator hint for err, an error returned by
// thebedb.New, or "" when there is nothing specific to add. Only a lock
// timeout (SQLSTATE 55P03, lock_not_available) or a deadlock (40P01) has a
// hint; RetryOnStartupLockConflict retries exactly those errors. The 55P03
// the migration raises itself when an index build is running on one of its
// tables gets a hint of its own.
func StartupMigrationHint(err error) string {
	pqErr, ok := isStartupLockConflict(err)
	if !ok {
		return ""
	}
	where := ""
	if pqErr.Where != "" {
		where = fmt.Sprintf(" (at: %s)", strings.Join(strings.Fields(pqErr.Where), " "))
	}
	if pqErr.Code == pqerror.LockNotAvailable && strings.HasPrefix(pqErr.Message, startupIndexBuildMsg) {
		return "The startup schema migration stopped without waiting for a table lock (SQLSTATE 55P03)" + where +
			" because an index build is running on that table: " + pqErr.Message + "." +
			" It was rolled back as a whole: it applied no schema change." +
			" Waiting for the lock while a CREATE INDEX CONCURRENTLY runs would deadlock with it, and Postgres would cancel the build." +
			" Let the build finish; follow it with:" +
			" SELECT pid, datname, relid::regclass, command, phase, blocks_done, blocks_total FROM pg_stat_progress_create_index;" +
			" (relid shows only to a superuser, a member of pg_read_all_stats or the build's own role)." +
			" Do not cancel or terminate the build to let jmdn start: it leaves an INVALID index behind, which startup rebuilds with writes blocked if it is one of jmdn's." +
			" jmdn retries on its own and starts once the build is done. See docs/audit/DB-TASK-POOLS.md, Rollout."
	}
	what := "timed out waiting for a table lock (SQLSTATE 55P03)"
	if pqErr.Code == pqerror.TRDeadlockDetected {
		what = "was cancelled in a lock deadlock with another session (SQLSTATE 40P01)"
	}
	step := "The startup schema migration " + what + where + " and was rolled back as a whole: it applied no schema change." +
		" It takes its table locks first, with lock_timeout 30s per lock, so it fails before building any index."
	if !strings.Contains(err.Error(), thebeMigrationErrPrefix) {
		// Not the migration: only a lock_timeout set for the database role or
		// the database (SHOW lock_timeout) bounds the other ThebeDB init steps.
		step = "A ThebeDB startup step other than the schema migration " + what + where + "." +
			" Those steps set no lock_timeout of their own: check for one set on the database role or the database" +
			" (SHOW lock_timeout; ALTER ROLE ... RESET lock_timeout)."
	}
	return step +
		" Another session holds a lock on a jmdn table: an open or idle-in-transaction session, a long query," +
		" a backup (pg_dump), or an autovacuum." +
		" List the sessions holding locks on the jmdn tables (jmdn's own waiting migration excluded) with:" +
		" SELECT DISTINCT a.pid, a.backend_type, a.state, a.xact_start, left(a.query, 120) AS query" +
		" FROM pg_locks l JOIN pg_stat_activity a ON a.pid = l.pid JOIN pg_class c ON c.oid = l.relation" +
		" WHERE l.granted AND a.datname = current_database() AND a.pid <> pg_backend_pid()" +
		" AND c.relname IN ('accounts','blocks','snapshots','transactions','zk_proofs','l1_finality','contract_receipts','contracts')" +
		" AND a.query NOT LIKE '%" + startupMigrationMarker + "%';" +
		" let it finish, or end it with SELECT pg_terminate_backend(PID) (the pid it shows)." +
		" Do not end an autovacuum shown as \"(to prevent wraparound)\": it starts again; let it finish," +
		" and do not end a CREATE INDEX CONCURRENTLY or REINDEX: it leaves an INVALID index behind, which startup rebuilds with writes blocked if it is one of jmdn's." +
		" jmdn retries on its own and starts once the lock is free. See docs/audit/DB-TASK-POOLS.md, Rollout."
}

// StartupRetryDelay is the wait before retry n (n >= 1) of a ThebeDB startup
// that failed on a table lock: 10 s, 20 s, 40 s, then 60 s for every later
// retry. There is no cap on the number of retries (see
// RetryOnStartupLockConflict).
func StartupRetryDelay(n int) time.Duration {
	switch {
	case n <= 1:
		return 10 * time.Second
	case n == 2:
		return 20 * time.Second
	case n == 3:
		return 40 * time.Second
	default:
		return 60 * time.Second
	}
}

// StartupLockRetry describes one failed startup attempt, for the caller's
// warning before the retry.
type StartupLockRetry struct {
	Attempt int           // failed attempt, from 1
	Wait    time.Duration // wait before the next attempt
	Err     error         // the attempt's error
	Hint    string        // StartupMigrationHint(Err)
}

// RetryOnStartupLockConflict calls open until it succeeds or fails with an
// error other than a Postgres lock timeout or deadlock, and returns that
// result. After a lock failure it calls onRetry (to log a warning), waits
// delay(n) before the n-th retry, and calls open again. It retries without a
// cap: the failure is transient (some session holds a lock on a jmdn table),
// and exiting does not help it (see the file comment). It returns early, with
// the last error joined with ctx's error, when ctx ends during a wait.
//
// open must be safe to call again after a lock failure. thebedb.New is: it
// returns no value on error and holds nothing of its own (the KV store and
// the SQL engine stay the caller's), and each step it runs is idempotent
// (InitSchema is CREATE TABLE IF NOT EXISTS; the migration is one transaction
// that rolled back as a whole; the divergence checks only read).
func RetryOnStartupLockConflict[T any](ctx context.Context, delay func(n int) time.Duration, open func() (T, error), onRetry func(StartupLockRetry)) (T, error) {
	for attempt := 1; ; attempt++ {
		v, err := open()
		if err == nil {
			return v, nil
		}
		if _, ok := isStartupLockConflict(err); !ok {
			return v, err
		}
		wait := delay(attempt)
		if onRetry != nil {
			onRetry(StartupLockRetry{Attempt: attempt, Wait: wait, Err: err, Hint: StartupMigrationHint(err)})
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			var zero T
			return zero, errors.Join(err, ctx.Err())
		case <-timer.C:
		}
	}
}
