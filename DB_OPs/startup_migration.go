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
// Each retry also names the sessions holding a conflicting lock
// (StartupLockHolders, one catalog query per failed attempt), and from the
// 5th failure in a row on it is marked Stuck, which main logs at ERROR
// instead of WARN, with the jmdn_startup_db_lock_failures gauge counting the
// failures, so a node that waits here for long gets noticed.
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
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lib/pq"
	"github.com/lib/pq/pqerror"

	"gossipnode/metrics"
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

// startupStuckAttempts is the number of lock failures in a row after which a
// startup counts as stuck: from that failed attempt on, StartupLockRetry.Stuck
// is true and main logs each retry at ERROR instead of WARN (jmdn keeps
// retrying). With StartupRetryDelay, the 5th failure comes after about
// 280 s when every attempt waits its full 30 s lock_timeout (5 x 30 s of
// waiting plus 10+20+40+60 s of backoff), or about 130 s when every attempt
// fails at once on a running index build. A var only so tests can lower it.
var startupStuckAttempts = 5

// startupLockHoldersTimeout bounds StartupLockHolders' catalog query.
const startupLockHoldersTimeout = 5 * time.Second

// startupLockHoldersQuery lists the sessions holding a lock that conflicts
// with the migration's up-front LOCK block (thebeprofile/schema.go, 0b): any
// granted lock on the tables it locks ACCESS EXCLUSIVE, and a lock stronger
// than SHARE on the ones it locks SHARE ($2). Table names and modes must
// match that block (TestStartupLockHoldersTablesMatchMigration).
//
// It reads pg_locks, not pg_blocking_pids(): by the time the attempt's error
// reaches Go, its transaction has rolled back and its session waits for
// nothing, so there is no waiter to ask about. One catalog query, no table
// lock. A role that is not a superuser or a member of pg_read_all_stats sees
// less of another role's session: its state, transaction start, client
// address and backend type come back NULL (left out of the line), its query as
// "<insufficient privilege>"; pid, user, application_name and the locks
// still show.
//
// Only the first keyword of the session's query is logged (SELECT, COPY,
// ALTER, ...): enough to tell a pg_dump from a stuck explorer query, while
// the query text, which can carry literal values, never reaches the journal.
const startupLockHoldersQuery = `
SELECT a.pid,
       coalesce(a.usename::text, ''),
       coalesce(a.application_name, ''),
       coalesce(host(a.client_addr), CASE WHEN a.client_port = -1 THEN 'local' ELSE '' END),
       coalesce(a.backend_type, ''),
       coalesce(a.state, ''),
       coalesce(extract(epoch FROM clock_timestamp() - a.xact_start)::float8, -1),
       left(upper(split_part(btrim(coalesce(a.query, '')), ' ', 1)), 16),
       string_agg(DISTINCT l.relation::regclass::text || ' ' || l.mode, ', '),
       count(*) OVER ()
  FROM pg_locks l
  JOIN pg_stat_activity a ON a.pid = l.pid
 WHERE l.locktype = 'relation' AND l.granted
   AND l.database = (SELECT oid FROM pg_database WHERE datname = current_database())
   AND l.pid <> pg_backend_pid()
   AND (l.relation IN (SELECT to_regclass(t) FROM unnest($1::text[]) AS t)
        OR (l.relation IN (SELECT to_regclass(t) FROM unnest($2::text[]) AS t)
            AND l.mode NOT IN ('AccessShareLock', 'RowShareLock', 'ShareLock')))
 GROUP BY a.pid, a.usename, a.application_name, a.client_addr, a.client_port, a.backend_type, a.state, a.xact_start, a.query
 ORDER BY a.xact_start NULLS LAST, a.pid
 LIMIT 5`

// startupLockExclusiveTables and startupLockShareTables are the tables the
// migration's up-front LOCK block locks ACCESS EXCLUSIVE and SHARE.
var (
	startupLockExclusiveTables = []string{"accounts", "blocks", "snapshots", "transactions", "zk_proofs", "l1_finality"}
	startupLockShareTables     = []string{"contract_receipts", "contracts"}
)

// StartupLockHolders lists, on one line, the sessions that hold a lock the
// startup migration's LOCK block conflicts with (at most 5, oldest
// transaction first): pid, user, application_name, client address, state,
// transaction age, the locks, and the first keyword of its query.
// It returns "" when there is none (the holder ended in the meantime, or the
// conflict was with an index build that has no lock left) and a short note
// when the query fails. It runs one catalog query on db, bounded by 5 s.
func StartupLockHolders(ctx context.Context, db *sql.DB) string {
	if db == nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, startupLockHoldersTimeout)
	defer cancel()
	rows, err := db.QueryContext(ctx, startupLockHoldersQuery, pq.Array(startupLockExclusiveTables), pq.Array(startupLockShareTables))
	if err != nil {
		return "(could not list them: " + err.Error() + ")"
	}
	defer rows.Close()
	var out []string
	total := 0
	for rows.Next() {
		var (
			pid                                             int
			user, app, client, backend, state, query, locks string
			xactAge                                         float64
		)
		if err := rows.Scan(&pid, &user, &app, &client, &backend, &state, &xactAge, &query, &locks, &total); err != nil {
			return "(could not list them: " + err.Error() + ")"
		}
		parts := []string{fmt.Sprintf("pid=%d user=%q app=%q", pid, user, app)}
		if client != "" {
			parts = append(parts, "client="+client)
		}
		if backend != "" && backend != "client backend" {
			parts = append(parts, fmt.Sprintf("type=%q", backend))
		}
		if state != "" {
			parts = append(parts, fmt.Sprintf("state=%q", state))
		}
		if xactAge >= 0 {
			parts = append(parts, "xact_age="+(time.Duration(xactAge*float64(time.Second))).Round(time.Second).String())
		}
		parts = append(parts, fmt.Sprintf("locks=%q query_kind=%q", locks, query))
		out = append(out, strings.Join(parts, " "))
	}
	if err := rows.Err(); err != nil {
		return "(could not list them: " + err.Error() + ")"
	}
	if total > len(out) {
		out = append(out, fmt.Sprintf("and %d more", total-len(out)))
	}
	return strings.Join(out, "; ")
}

// StartupLockRetry describes one failed startup attempt, for the caller's
// log line before the retry.
type StartupLockRetry struct {
	Attempt int           // failed attempt, from 1
	Wait    time.Duration // wait before the next attempt
	Elapsed time.Duration // since the first attempt started
	Err     error         // the attempt's error
	Hint    string        // StartupMigrationHint(Err)
	Holders string        // the holders func's answer (StartupLockHolders); "" when none were found
	Stuck   bool          // Attempt >= startupStuckAttempts (5): log at ERROR, not WARN
}

// Message is the retry's log line (without the level and the hint): the
// attempt, the error, and the sessions holding a conflicting lock.
func (r StartupLockRetry) Message() string {
	holders := r.Holders
	if holders == "" {
		holders = "none found now (the holder may have just ended)"
	}
	prefix := ""
	if r.Stuck {
		prefix = fmt.Sprintf("startup stuck for %s: ", r.Elapsed.Round(time.Second))
	}
	return fmt.Sprintf("%sdb init attempt %d failed on a table lock, retrying in %s: %v; sessions holding a conflicting lock: %s",
		prefix, r.Attempt, r.Wait, r.Err, holders)
}

// RetryOnStartupLockConflict calls open until it succeeds or fails with an
// error other than a Postgres lock timeout or deadlock, and returns that
// result. After a lock failure it asks holders (if not nil) for the sessions
// holding a conflicting lock, sets the jmdn_startup_db_lock_failures gauge to
// the number of failures in a row, calls onRetry (to log the retry: WARN, or
// ERROR once Stuck), waits delay(n) before the n-th retry, and calls open
// again. On success it sets the gauge back to 0. It retries without a cap:
// the failure is transient (some session holds a lock on a jmdn table), and
// exiting does not help it (see the file comment). It returns early, with
// the last error joined with ctx's error, when ctx ends during a wait.
//
// open must be safe to call again after a lock failure. thebedb.New is: it
// returns no value on error and holds nothing of its own (the KV store and
// the SQL engine stay the caller's), and each step it runs is idempotent
// (InitSchema is CREATE TABLE IF NOT EXISTS; the migration is one transaction
// that rolled back as a whole; the divergence checks only read).
func RetryOnStartupLockConflict[T any](ctx context.Context, delay func(n int) time.Duration, open func() (T, error), holders func(context.Context) string, onRetry func(StartupLockRetry)) (T, error) {
	start := time.Now()
	for attempt := 1; ; attempt++ {
		v, err := open()
		if err == nil {
			metrics.SetStartupDBLockFailures(0)
			return v, nil
		}
		if _, ok := isStartupLockConflict(err); !ok {
			return v, err
		}
		metrics.SetStartupDBLockFailures(attempt)
		r := StartupLockRetry{Attempt: attempt, Wait: delay(attempt), Elapsed: time.Since(start), Err: err,
			Hint: StartupMigrationHint(err), Stuck: attempt >= startupStuckAttempts}
		if holders != nil {
			r.Holders = holders(ctx)
		}
		if onRetry != nil {
			onRetry(r)
		}
		timer := time.NewTimer(r.Wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			var zero T
			return zero, errors.Join(err, ctx.Err())
		case <-timer.C:
		}
	}
}
