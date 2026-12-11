//go:build pgtest

package DB_OPs

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	thebedb "github.com/JupiterMetaLabs/ThebeDB"
	"github.com/JupiterMetaLabs/ThebeDB/pkg/kv"
	"github.com/JupiterMetaLabs/ThebeDB/pkg/profile"
	thebeSql "github.com/JupiterMetaLabs/ThebeDB/pkg/sql"

	"gossipnode/DB_OPs/thebeprofile"
)

// shortLockProfile is the JMDN profile with the startup migration's 30 s
// lock_timeout cut to 1 s, so the test does not wait 30 s per attempt.
type shortLockProfile struct{ *thebeprofile.JMDNProfile }

func (p shortLockProfile) GetMigration() string {
	return strings.Replace(p.JMDNProfile.GetMigration(), "SET LOCAL lock_timeout = '30s';", "SET LOCAL lock_timeout = '1s';", 1)
}

// The startup main.go runs: thebedb.New retried by RetryOnStartupLockConflict
// on an upgrade boot while another session holds ACCESS SHARE on blocks.
// Each blocked attempt fails at the up-front LOCK with the hint, the same KV
// store and SQL engine are reused for the next attempt, and once the lock is
// released the next attempt runs the whole migration and returns a working
// ThebeDB. No session is left idle in a transaction.
func TestRetryOnStartupLockConflict_ThebeDBNew_PG(t *testing.T) {
	base := strings.TrimSpace(os.Getenv("JMDN_TEST_PG_DSN"))
	if base == "" {
		t.Skip("set JMDN_TEST_PG_DSN to run Postgres-backed tests")
	}
	admin, err := sql.Open("postgres", base+" dbname=postgres")
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	name := fmt.Sprintf("startupretry_%d", time.Now().UnixNano())
	if _, err := admin.Exec("CREATE DATABASE " + name); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = admin.Exec("DROP DATABASE IF EXISTS " + name + " WITH (FORCE)") }()

	db, err := sql.Open("postgres", base+" dbname="+name)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// A database from before the covering index.
	if _, err := db.Exec(thebeprofile.NewJMDNProfile().GetMigration()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DROP INDEX idx_accounts_address_lower_leaf;
		CREATE INDEX idx_accounts_address_lower ON accounts(LOWER(address), address)`); err != nil {
		t.Fatal(err)
	}

	holder, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback() }()
	if _, err := holder.Exec(`LOCK TABLE blocks IN ACCESS SHARE MODE`); err != nil {
		t.Fatal(err)
	}

	kvStore, err := kv.NewStore(kv.Config{Backend: kv.BackendBadger, Path: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	sqlEngine := thebeSql.NewSQLEngineFromDB(db)
	reg := profile.NewRegistry()
	reg.Register(shortLockProfile{thebeprofile.NewJMDNProfile()})

	var retries []StartupLockRetry
	opens := 0
	tdb, err := RetryOnStartupLockConflict(context.Background(),
		func(int) time.Duration { return 100 * time.Millisecond },
		func() (*thebedb.ThebeDB, error) {
			opens++
			return thebedb.New(kvStore, sqlEngine, thebedb.WithProfileRegistry(reg))
		},
		func(r StartupLockRetry) {
			retries = append(retries, r)
			t.Logf("attempt %d failed, retry in %s: %v", r.Attempt, r.Wait, r.Err)
			if r.Attempt == 2 {
				if err := holder.Rollback(); err != nil {
					t.Errorf("release the lock: %v", err)
				}
			}
		})
	if err != nil {
		t.Fatalf("startup after the lock was released: %v", err)
	}
	defer tdb.Close()
	if opens != 3 || len(retries) != 2 {
		t.Fatalf("opens=%d retries=%d, want 3 and 2", opens, len(retries))
	}
	for _, r := range retries {
		if !strings.Contains(r.Err.Error(), thebeMigrationErrPrefix) || !strings.Contains(r.Err.Error(), "lock timeout") {
			t.Errorf("attempt %d: want a lock timeout in the profile migration, got %v", r.Attempt, r.Err)
		}
		if !strings.Contains(r.Hint, "LOCK TABLE blocks IN ACCESS EXCLUSIVE MODE") || !strings.Contains(r.Hint, "applied no schema change") {
			t.Errorf("attempt %d: hint = %s", r.Attempt, r.Hint)
		}
	}
	if derr := tdb.Diverged(); derr != nil {
		t.Fatalf("store reports diverged: %v", derr)
	}

	var leafValid, oldGone bool
	if err := db.QueryRow(`SELECT
		COALESCE((SELECT i.indisvalid FROM pg_index i WHERE i.indexrelid = to_regclass('idx_accounts_address_lower_leaf')), false),
		to_regclass('idx_accounts_address_lower') IS NULL`).Scan(&leafValid, &oldGone); err != nil {
		t.Fatal(err)
	}
	if !leafValid || !oldGone {
		t.Fatalf("after the successful attempt: covering index valid=%v, old index dropped=%v", leafValid, oldGone)
	}
	var idleInTx int
	if err := admin.QueryRow(`SELECT count(*) FROM pg_stat_activity WHERE datname = $1 AND state LIKE 'idle in transaction%'`, name).Scan(&idleInTx); err != nil {
		t.Fatal(err)
	}
	if idleInTx != 0 {
		t.Fatalf("%d sessions left idle in a transaction", idleInTx)
	}
}
