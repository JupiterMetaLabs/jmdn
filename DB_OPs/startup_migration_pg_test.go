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
	"github.com/prometheus/client_golang/prometheus/testutil"

	"gossipnode/DB_OPs/thebeprofile"
	"gossipnode/metrics"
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
		func(ctx context.Context) string { return StartupLockHolders(ctx, db) },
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
		if !strings.Contains(r.Holders, `locks="blocks AccessShareLock"`) || strings.Count(r.Holders, "pid=") != 1 {
			t.Errorf("attempt %d: holders = %s, want the one session holding ACCESS SHARE on blocks", r.Attempt, r.Holders)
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

// newStartupTestDB creates a scratch database, dropped at the end of the
// test, and returns its DSN and an open handle.
func newStartupTestDB(t *testing.T, prefix string) (string, *sql.DB) {
	t.Helper()
	base := strings.TrimSpace(os.Getenv("JMDN_TEST_PG_DSN"))
	if base == "" {
		t.Skip("set JMDN_TEST_PG_DSN to run Postgres-backed tests")
	}
	admin, err := sql.Open("postgres", base+" dbname=postgres")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	name := fmt.Sprintf("%s_%d", prefix, time.Now().UnixNano())
	if _, err := admin.Exec("CREATE DATABASE " + name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.Exec("DROP DATABASE IF EXISTS " + name + " WITH (FORCE)") })
	dsn := base + " dbname=" + name
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return dsn, db
}

// A start stuck behind another program's open transaction on accounts: each
// failed attempt names the blocking session (its application_name, its lock,
// its state), the retries escalate to Stuck (ERROR in main) from the N-th
// failure in a row on, the gauge follows, and once the transaction ends the
// next attempt starts ThebeDB. N and the backoff are lowered for the test.
func TestStartupLockHolders_NamesBlockerAndEscalates_PG(t *testing.T) {
	dsn, db := newStartupTestDB(t, "startupholders")
	if _, err := db.Exec(thebeprofile.NewJMDNProfile().GetMigration()); err != nil {
		t.Fatal(err)
	}

	// Another program (an explorer) left a transaction open after reading
	// accounts.
	const app = "explorer_holds_accounts"
	other, err := sql.Open("postgres", dsn+" application_name="+app)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	holder, err := other.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback() }()
	if _, err := holder.Exec(`SELECT count(*) FROM accounts`); err != nil {
		t.Fatal(err)
	}

	defer func(n int) { startupStuckAttempts = n }(startupStuckAttempts)
	startupStuckAttempts = 3

	kvStore, err := kv.NewStore(kv.Config{Backend: kv.BackendBadger, Path: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	sqlEngine := thebeSql.NewSQLEngineFromDB(db)
	reg := profile.NewRegistry()
	reg.Register(shortLockProfile{thebeprofile.NewJMDNProfile()})

	var retries []StartupLockRetry
	var gauge []float64
	tdb, err := RetryOnStartupLockConflict(context.Background(),
		func(int) time.Duration { return 50 * time.Millisecond },
		func() (*thebedb.ThebeDB, error) {
			return thebedb.New(kvStore, sqlEngine, thebedb.WithProfileRegistry(reg))
		},
		func(ctx context.Context) string { return StartupLockHolders(ctx, db) },
		func(r StartupLockRetry) {
			retries = append(retries, r)
			gauge = append(gauge, testutil.ToFloat64(metrics.StartupDBLockFailuresGauge))
			t.Logf("stuck=%v %s", r.Stuck, r.Message())
			if r.Attempt == 4 {
				if err := holder.Rollback(); err != nil {
					t.Errorf("end the blocking transaction: %v", err)
				}
			}
		})
	if err != nil {
		t.Fatalf("startup after the blocking transaction ended: %v", err)
	}
	defer tdb.Close()
	if len(retries) != 4 {
		t.Fatalf("%d retries, want 4", len(retries))
	}
	for i, r := range retries {
		msg := r.Message()
		if strings.Contains(msg, "FROM accounts") {
			t.Fatalf("the retry line logs the query text: %s", msg)
		}
		for _, want := range []string{`app="` + app + `"`, `locks="accounts AccessShareLock"`, `state="idle in transaction"`, " xact_age=", `query_kind="SELECT"`, "lock timeout"} {
			if !strings.Contains(msg, want) {
				t.Errorf("attempt %d: message lacks %s: %s", r.Attempt, want, msg)
			}
		}
		if wantStuck := r.Attempt >= 3; r.Stuck != wantStuck || strings.HasPrefix(msg, "startup stuck for ") != wantStuck {
			t.Errorf("attempt %d: Stuck=%v message=%.40q, want stuck=%v", r.Attempt, r.Stuck, msg, wantStuck)
		}
		if gauge[i] != float64(r.Attempt) {
			t.Errorf("attempt %d: gauge %v", r.Attempt, gauge[i])
		}
	}
	if v := testutil.ToFloat64(metrics.StartupDBLockFailuresGauge); v != 0 {
		t.Errorf("gauge after startup = %v, want 0", v)
	}
	if h := StartupLockHolders(context.Background(), db); h != "" {
		t.Errorf("holders after the transaction ended = %s, want none", h)
	}
}

// A lock on contracts or contract_receipts weaker than the migration's SHARE
// lock (a reader) blocks nothing and is not listed; a writer's is.
func TestStartupLockHolders_ShareTablesListOnlyConflicts_PG(t *testing.T) {
	dsn, db := newStartupTestDB(t, "startupholdershare")
	if _, err := db.Exec(thebeprofile.NewJMDNProfile().GetMigration()); err != nil {
		t.Fatal(err)
	}
	other, err := sql.Open("postgres", dsn+" application_name=contract_reader")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	tx, err := other.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`SELECT count(*) FROM contracts`); err != nil {
		t.Fatal(err)
	}
	if h := StartupLockHolders(context.Background(), db); h != "" {
		t.Fatalf("a reader of contracts is listed: %s", h)
	}
	if _, err := tx.Exec(`LOCK TABLE contracts IN ROW EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	if h := StartupLockHolders(context.Background(), db); !strings.Contains(h, `app="contract_reader"`) || !strings.Contains(h, "contracts RowExclusiveLock") {
		t.Fatalf("a writer on contracts is not listed: %q", h)
	}
}

// ThebeDB's own InitSchema runs before the migration, outside its
// lock_timeout, and jmdn cannot set one on it (thebedb.New runs it on the
// pool with context.Background()). On a database it already set up it is
// CREATE TABLE IF NOT EXISTS on existing tables, which takes no lock on them:
// even an ACCESS EXCLUSIVE lock held on all three does not make it wait.
// This pins that (ThebeDB v0.2.0, PG 16) so the gap documented in
// thebeprofile/schema.go and docs/audit/DB-TASK-POOLS.md stays as described.
func TestThebeInitSchemaDoesNotWaitOnTableLocks_PG(t *testing.T) {
	_, db := newStartupTestDB(t, "startupinitschema")
	sqlEngine := thebeSql.NewSQLEngineFromDB(db)
	if err := sqlEngine.InitSchema(context.Background()); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`LOCK TABLE __sys_projection_state, __sys_quarantine, projection_state IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := sqlEngine.InitSchema(ctx); err != nil {
		t.Fatalf("InitSchema waited on (or failed behind) a lock on its existing tables: %v", err)
	}
}
