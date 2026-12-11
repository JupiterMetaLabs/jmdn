package DB_OPs

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/lib/pq"
	"github.com/lib/pq/pqerror"
)

// thebedb.New wraps the migration error with %w ("thebedb: profile migration:
// %w"); the hint must see through that.
func TestStartupMigrationHint_LockTimeout(t *testing.T) {
	pqErr := &pq.Error{Code: pqerror.LockNotAvailable, Message: "canceling statement due to lock timeout",
		Where: "SQL statement \"DROP INDEX idx_accounts_address_lower\""}
	err := fmt.Errorf("thebedb: profile migration: %w", pqErr)
	hint := StartupMigrationHint(err)
	for _, want := range []string{"lock_timeout", "rolled back", "no schema change was applied", "pg_locks", "DB-TASK-POOLS.md", "DROP INDEX idx_accounts_address_lower"} {
		if !strings.Contains(hint, want) {
			t.Errorf("hint lacks %q: %s", want, hint)
		}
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
