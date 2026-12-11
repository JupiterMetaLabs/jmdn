// MODULE: DB_OPs/startup_migration.go
// PURPOSE: Turns a startup schema-migration failure into an operator hint for
// the FATAL boot line in main.go. The migration (thebeprofile.GetMigration)
// runs as one implicit transaction under SET LOCAL lock_timeout, so a session
// holding a lock on a jmdn table makes it fail with SQLSTATE 55P03 instead of
// hanging startup; the hint says what happened and what to do.

package DB_OPs

import (
	"errors"
	"fmt"

	"github.com/lib/pq"
	"github.com/lib/pq/pqerror"
)

// StartupMigrationHint returns an operator hint for err, an error returned by
// thebedb.New, or "" when there is nothing specific to add. Only a lock
// timeout in the startup migration (SQLSTATE 55P03, lock_not_available) has a
// hint today.
func StartupMigrationHint(err error) string {
	var pqErr *pq.Error
	if !errors.As(err, &pqErr) || pqErr.Code != pqerror.LockNotAvailable {
		return ""
	}
	where := ""
	if pqErr.Where != "" {
		where = fmt.Sprintf(" (at: %s)", pqErr.Where)
	}
	return "the startup schema migration waited more than its lock_timeout (30s) for a table lock" + where +
		" and was rolled back: no schema change was applied. Another session holds a lock on a jmdn table" +
		" (an open or idle-in-transaction session, a long query, a backup, or a CREATE INDEX CONCURRENTLY still running)." +
		" Find it with: SELECT l.relation::regclass, a.pid, a.state, a.xact_start, a.query FROM pg_locks l" +
		" JOIN pg_stat_activity a ON a.pid = l.pid WHERE l.relation IS NOT NULL AND a.datname = current_database()" +
		" AND a.pid <> pg_backend_pid(); let it finish or end it (SELECT pg_terminate_backend(PID), with the pid it shows), then start jmdn again." +
		" See docs/audit/DB-TASK-POOLS.md, Rollout."
}
