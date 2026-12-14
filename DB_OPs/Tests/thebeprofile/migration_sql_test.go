package thebeprofile_test

import (
	"regexp"
	"strings"
	"testing"

	"gossipnode/DB_OPs/thebeprofile"
)

// Structure checks on the startup migration that need no database. The
// Postgres-backed behaviour (invalid index rebuilt, idempotent re-run, lock
// timeout rolls back) is in DB_OPs/thebegateway/accounts_pg_test.go (pgtest).

// splitTopLevelSQL splits sql into its top-level statements: `--` comments are
// dropped, and a `;` inside a '...' or "..." literal or a $tag$...$tag$ body
// (DO blocks, function bodies) does not end a statement. Each statement is
// returned trimmed and with whitespace runs collapsed to one space.
func splitTopLevelSQL(t *testing.T, sql string) []string {
	t.Helper()
	dollarTag := regexp.MustCompile(`^\$[A-Za-z_][A-Za-z_0-9]*\$|^\$\$`)
	var stmts []string
	var cur strings.Builder
	flush := func() {
		if s := strings.Join(strings.Fields(cur.String()), " "); s != "" {
			stmts = append(stmts, s)
		}
		cur.Reset()
	}
	for i := 0; i < len(sql); {
		rest := sql[i:]
		switch {
		case strings.HasPrefix(rest, "--"):
			nl := strings.IndexByte(rest, '\n')
			if nl < 0 {
				i = len(sql)
			} else {
				i += nl
			}
		case rest[0] == '\'' || rest[0] == '"':
			end := strings.IndexByte(rest[1:], rest[0])
			if end < 0 {
				t.Fatalf("unterminated %c literal at offset %d", rest[0], i)
			}
			cur.WriteString(rest[:end+2])
			i += end + 2
		case rest[0] == '$' && dollarTag.MatchString(rest):
			tag := dollarTag.FindString(rest)
			end := strings.Index(rest[len(tag):], tag)
			if end < 0 {
				t.Fatalf("unterminated %s body at offset %d", tag, i)
			}
			n := len(tag) + end + len(tag)
			cur.WriteString(rest[:n])
			i += n
		case rest[0] == ';':
			flush()
			i++
		default:
			cur.WriteByte(rest[0])
			i++
		}
	}
	flush()
	return stmts
}

func migrationStatements(t *testing.T) []string {
	t.Helper()
	stmts := splitTopLevelSQL(t, thebeprofile.NewJMDNProfile().GetMigration())
	if len(stmts) < 10 {
		t.Fatalf("startup migration split into %d statements; the splitter or the migration is broken", len(stmts))
	}
	return stmts
}

// indexOf returns the position of the first statement for which match is true,
// or -1.
func indexOf(stmts []string, match func(string) bool) int {
	for i, s := range stmts {
		if match(s) {
			return i
		}
	}
	return -1
}

func TestStartupMigration_SplitterHandlesBodies(t *testing.T) {
	got := splitTopLevelSQL(t, "SET LOCAL a = '1;2'; -- c;\nDO $x$ BEGIN PERFORM 1; END $x$;\nCREATE FUNCTION f() RETURNS int LANGUAGE sql AS $$ SELECT 1; $$;")
	want := []string{"SET LOCAL a = '1;2'", "DO $x$ BEGIN PERFORM 1; END $x$", "CREATE FUNCTION f() RETURNS int LANGUAGE sql AS $$ SELECT 1; $$"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("split = %q, want %q", got, want)
	}
}

// The lock timeout must be the first statement, or the statements before it
// can still wait on a lock without bound.
func TestStartupMigration_LockTimeoutIsFirstStatement(t *testing.T) {
	stmts := migrationStatements(t)
	if stmts[0] != "SET LOCAL lock_timeout = '30s'" {
		t.Fatalf("first statement = %q, want SET LOCAL lock_timeout = '30s'", stmts[0])
	}
	for i, s := range stmts[1:] {
		if strings.Contains(strings.ToLower(s), "lock_timeout") {
			t.Errorf("statement %d sets lock_timeout again: %q", i+1, s)
		}
	}
}

// SET LOCAL lasts, and the batch rolls back as a whole, only while the batch
// is one implicit transaction. Transaction control would end it early; a
// session-level SET would stay on the pooled connection; CONCURRENTLY cannot
// run inside a transaction at all.
func TestStartupMigration_StaysOneTransaction(t *testing.T) {
	txControl := regexp.MustCompile(`(?i)^(BEGIN|COMMIT|ROLLBACK|ABORT|END|START\s+TRANSACTION|SAVEPOINT|RELEASE|PREPARE\s+TRANSACTION)\b`)
	sessionSet := regexp.MustCompile(`(?i)^(SET|RESET)\b`)
	concurrently := regexp.MustCompile(`(?i)^(CREATE\s+(UNIQUE\s+)?INDEX|DROP\s+INDEX|REINDEX)\b.*\bCONCURRENTLY\b`)
	for i, s := range migrationStatements(t) {
		if txControl.MatchString(s) {
			t.Errorf("statement %d is transaction control: %q", i, s)
		}
		if sessionSet.MatchString(s) && !strings.HasPrefix(s, "SET LOCAL ") {
			t.Errorf("statement %d is a session-level SET/RESET: %q", i, s)
		}
		if concurrently.MatchString(s) {
			t.Errorf("statement %d uses CONCURRENTLY, which cannot run in the migration transaction: %q", i, s)
		}
	}
}

// An invalid index left by a failed CREATE INDEX CONCURRENTLY is dropped
// before the CREATE INDEX IF NOT EXISTS that would otherwise skip it, and the
// old index is dropped only behind the validity check.
func TestStartupMigration_InvalidIndexGuardOrder(t *testing.T) {
	stmts := migrationStatements(t)
	guard := indexOf(stmts, func(s string) bool {
		return strings.HasPrefix(s, "DO ") && strings.Contains(s, "NOT i.indisvalid") &&
			strings.Contains(s, "'idx_accounts_address_lower_leaf'") && strings.Contains(s, "'idx_accounts_nonce'") &&
			strings.Contains(s, "i.indrelid = 'accounts'::regclass") && strings.Contains(s, "DROP INDEX")
	})
	createLeaf := indexOf(stmts, func(s string) bool {
		return strings.HasPrefix(s, "CREATE INDEX IF NOT EXISTS idx_accounts_address_lower_leaf ")
	})
	createNonce := indexOf(stmts, func(s string) bool {
		return strings.HasPrefix(s, "CREATE INDEX IF NOT EXISTS idx_accounts_nonce ")
	})
	dropOld := indexOf(stmts, func(s string) bool {
		return strings.HasPrefix(s, "DO ") && strings.Contains(s, "c.relname = 'idx_accounts_address_lower'")
	})
	if guard < 0 || createLeaf < 0 || createNonce < 0 || dropOld < 0 {
		t.Fatalf("statement positions: guard=%d createLeaf=%d createNonce=%d dropOld=%d (all must exist)", guard, createLeaf, createNonce, dropOld)
	}
	if guard >= createLeaf || guard >= createNonce || createLeaf >= dropOld {
		t.Fatalf("order must be guard < CREATE leaf/nonce and CREATE leaf < old-index drop; got guard=%d createLeaf=%d createNonce=%d dropOld=%d", guard, createLeaf, createNonce, dropOld)
	}
	if s := stmts[dropOld]; !strings.Contains(s, "c.relname = 'idx_accounts_address_lower_leaf' AND i.indisvalid") {
		t.Fatalf("old-index drop is not behind the new index's validity check: %q", s)
	}
	for i, s := range stmts {
		if strings.HasPrefix(s, "DROP INDEX") && strings.Contains(s, "idx_accounts_address_lower") {
			t.Errorf("statement %d drops an accounts address index without the validity check: %q", i, s)
		}
	}
}

// The second statement takes every table lock the batch needs, before any
// index build, so a start blocked by another session fails before it builds
// or writes anything. Every table the batch creates must be in it, in the
// order the batch creates them (the order the batch first locks them), and
// each must be skipped when it does not exist yet. Before each LOCK it must
// check for an index build running on the table and fail at once with
// lock_not_available if there is one (waiting would deadlock with a CREATE
// INDEX CONCURRENTLY). The modes are checked against what the batch really
// takes in pg_locks by DB_OPs/thebegateway/accounts_pg_test.go,
// TestAccounts_StartupDDLLocksUpFront, and the index-build check by
// TestAccounts_StartupDDLDoesNotWaitOnIndexBuild (pgtest).
func TestStartupMigration_LocksTablesUpFront(t *testing.T) {
	stmts := migrationStatements(t)
	if len(stmts) < 2 {
		t.Fatal("migration has fewer than two statements")
	}
	lockBlock := stmts[1]
	if !strings.HasPrefix(lockBlock, "DO $jmdn_lock$") {
		t.Fatalf("second statement = %.120q, want the DO $jmdn_lock$ block", lockBlock)
	}
	// The same index-build check, right before each LOCK, in both loops.
	const buildCheck = "rel := to_regclass(tbl); IF rel IS NOT NULL THEN" +
		" SELECT p.pid INTO builder FROM pg_stat_progress_create_index p JOIN pg_locks l ON l.pid = p.pid" +
		" WHERE l.locktype = 'relation' AND l.granted AND l.relation = rel" +
		" AND l.database = (SELECT oid FROM pg_database WHERE datname = current_database()) LIMIT 1;" +
		" IF builder IS NOT NULL THEN RAISE EXCEPTION 'jmdn migration: a CREATE INDEX (or REINDEX) is in progress on table % (pid %); not waiting for its lock', rel, builder" +
		" USING ERRCODE = 'lock_not_available',"
	loops := strings.Split(lockBlock, "END LOOP;")
	if len(loops) != 3 {
		t.Fatalf("lock block has %d loops, want 2: %s", len(loops)-1, lockBlock)
	}
	for i, mode := range []string{"ACCESS EXCLUSIVE", "SHARE"} {
		body := loops[i]
		lock := "END IF; EXECUTE format('LOCK TABLE %s IN " + mode + " MODE', rel); END IF;"
		check, lk := strings.Index(body, buildCheck), strings.Index(body, lock)
		if check < 0 || lk < 0 || check > lk || strings.Count(body, "EXECUTE") != 1 {
			t.Errorf("loop %d: want the index-build check, then LOCK ... IN %s MODE: %s", i+1, mode, body)
		}
	}
	if n := strings.Count(lockBlock, "EXECUTE format('LOCK TABLE"); n != 2 {
		t.Errorf("lock block has %d LOCK statements, want 2 (one per loop): %s", n, lockBlock)
	}
	arrays := regexp.MustCompile(`FOREACH tbl IN ARRAY ARRAY\[([^\]]*)\]`).FindAllStringSubmatch(lockBlock, -1)
	if len(arrays) != 2 {
		t.Fatalf("lock block has %d table lists, want 2 (ACCESS EXCLUSIVE, then SHARE): %s", len(arrays), lockBlock)
	}
	var locked []string
	for _, a := range arrays {
		for _, name := range strings.Split(a[1], ",") {
			locked = append(locked, strings.Trim(strings.TrimSpace(name), "'"))
		}
	}

	createTable := regexp.MustCompile(`^CREATE TABLE IF NOT EXISTS ([a-z_0-9]+) `)
	var created []string
	for _, s := range stmts {
		if m := createTable.FindStringSubmatch(s); m != nil {
			created = append(created, m[1])
		}
	}
	if strings.Join(locked, ",") != strings.Join(created, ",") {
		t.Fatalf("lock block tables %v, want every table the batch creates, in creation order: %v", locked, created)
	}
	if got := strings.Join(locked[:6], ","); got != "accounts,blocks,snapshots,transactions,zk_proofs,l1_finality" {
		t.Fatalf("ACCESS EXCLUSIVE list = %s", got)
	}

	// Nothing that can build or wait comes before it.
	firstIndex := indexOf(stmts, func(s string) bool { return strings.HasPrefix(s, "CREATE INDEX") })
	if firstIndex < 2 {
		t.Fatalf("first CREATE INDEX at statement %d, want after the lock block (1)", firstIndex)
	}
}
