//go:build pgtest

// Postgres-backed tests for the account listing / lookup queries and their
// indexes (accountsdb-pool-exhaustion follow-up). Each test gets a fresh
// database with the real startup DDL (thebeprofile.GetMigration).
//
//	JMDN_TEST_PG_DSN="host=127.0.0.1 user=postgres sslmode=disable" \
//	  go test -tags pgtest ./DB_OPs/thebegateway/ -run TestAccounts -v

package thebegateway_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/lib/pq"
	"github.com/lib/pq/pqerror"

	"gossipnode/DB_OPs"
	"gossipnode/DB_OPs/thebegateway"
	"gossipnode/DB_OPs/thebeprofile"
)

func freshDB(t *testing.T) *sql.DB {
	t.Helper()
	base := strings.TrimSpace(os.Getenv("JMDN_TEST_PG_DSN"))
	if base == "" {
		t.Skip("set JMDN_TEST_PG_DSN to run Postgres-backed tests")
	}
	admin, err := sql.Open("postgres", base+" dbname=postgres")
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	name := fmt.Sprintf("acctpg_%d", time.Now().UnixNano())
	if _, err := admin.Exec("CREATE DATABASE " + name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if a, err := sql.Open("postgres", base+" dbname=postgres"); err == nil {
			_, _ = a.Exec("DROP DATABASE IF EXISTS " + name + " WITH (FORCE)")
			_ = a.Close()
		}
	})
	db, err := sql.Open("postgres", base+" dbname="+name)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(thebeprofile.NewJMDNProfile().GetMigration()); err != nil {
		t.Fatalf("apply startup DDL: %v", err)
	}
	return db
}

// seedAccounts inserts n accounts with checksummed addresses (the production
// write form, backend.toAccountRecord) and nonce = i+1. Returns the addresses.
func seedAccounts(t *testing.T, db *sql.DB, n int) []common.Address {
	t.Helper()
	addrs := make([]common.Address, n)
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	stmt, err := tx.Prepare(`INSERT INTO accounts (address, did_address, balance_wei, nonce, account_type) VALUES ($1,$2,'0',$3,1)`)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < n; i++ {
		a := common.BytesToAddress(crypto.Keccak256([]byte(fmt.Sprintf("acct-%d", i)))[12:])
		addrs[i] = a
		if _, err := stmt.Exec(a.Hex(), "did:jmdt:test:"+a.Hex(), fmt.Sprint(i+1)); err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("ANALYZE accounts"); err != nil {
		t.Fatal(err)
	}
	return addrs
}

// The keyset listing returns every account exactly once, in exactly the order
// the OFFSET listing (the P2.5 fingerprint's canonical order) returns them.
func TestAccounts_KeysetEqualsOffsetOrder(t *testing.T) {
	db := freshDB(t)
	r := thebegateway.NewThebeReader(db, nil, nil)
	ctx := context.Background()
	const n, page = 2503, 100 // not a multiple of page: exercises the short last page
	seedAccounts(t, db, n)

	var offsetOrder []string
	for off := 0; ; off += page {
		recs, err := r.ListAccountsPaginated(ctx, page, off)
		if err != nil {
			t.Fatal(err)
		}
		if len(recs) == 0 {
			break
		}
		for _, rec := range recs {
			offsetOrder = append(offsetOrder, rec.Address)
		}
	}

	var keysetOrder []string
	after := ""
	for {
		recs, err := r.ListAccountsAfter(ctx, after, page)
		if err != nil {
			t.Fatal(err)
		}
		if len(recs) == 0 {
			break
		}
		for _, rec := range recs {
			keysetOrder = append(keysetOrder, rec.Address)
		}
		// The cursor production uses: common.Address.Hex() of the last row.
		after = common.HexToAddress(recs[len(recs)-1].Address).Hex()
	}

	if len(keysetOrder) != n || len(offsetOrder) != n {
		t.Fatalf("row counts: keyset=%d offset=%d want %d", len(keysetOrder), len(offsetOrder), n)
	}
	for i := range offsetOrder {
		if offsetOrder[i] != keysetOrder[i] {
			t.Fatalf("order differs at %d: offset=%s keyset=%s", i, offsetOrder[i], keysetOrder[i])
		}
	}
	if !sort.SliceIsSorted(keysetOrder, func(i, j int) bool {
		return strings.ToLower(keysetOrder[i]) < strings.ToLower(keysetOrder[j])
	}) {
		t.Fatal("keyset listing is not in ascending LOWER(address) order")
	}
}

// The cursor is case-insensitive: a lowercase cursor and a checksummed cursor
// yield the same next page, and the listing never revisits the cursor row.
func TestAccounts_KeysetCursorCaseInsensitive(t *testing.T) {
	db := freshDB(t)
	r := thebegateway.NewThebeReader(db, nil, nil)
	ctx := context.Background()
	seedAccounts(t, db, 50)
	first, err := r.ListAccountsAfter(ctx, "", 10)
	if err != nil || len(first) != 10 {
		t.Fatalf("first page: %v len=%d", err, len(first))
	}
	cur := first[9].Address
	a, err := r.ListAccountsAfter(ctx, strings.ToLower(cur), 10)
	if err != nil {
		t.Fatal(err)
	}
	b, err := r.ListAccountsAfter(ctx, strings.ToUpper(cur[:2])+strings.ToUpper(cur[2:]), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(a) != 10 || len(b) != 10 || a[0].Address != b[0].Address {
		t.Fatalf("case-dependent cursor: lower→%v upper→%v", a[0].Address, b[0].Address)
	}
	if strings.EqualFold(a[0].Address, cur) {
		t.Fatal("keyset revisited the cursor row")
	}
}

// Accounts inserted mid-listing never cause a repeat (the OFFSET cursor could
// repeat a row when an insert landed before the current offset).
func TestAccounts_KeysetNoRepeatUnderConcurrentInsert(t *testing.T) {
	db := freshDB(t)
	r := thebegateway.NewThebeReader(db, nil, nil)
	ctx := context.Background()
	seedAccounts(t, db, 500)
	seen := map[string]bool{}
	after := ""
	for page := 0; ; page++ {
		recs, err := r.ListAccountsAfter(ctx, after, 50)
		if err != nil {
			t.Fatal(err)
		}
		if len(recs) == 0 {
			break
		}
		for _, rec := range recs {
			if seen[rec.Address] {
				t.Fatalf("account %s returned twice", rec.Address)
			}
			seen[rec.Address] = true
		}
		after = recs[len(recs)-1].Address
		if page == 2 { // insert accounts that sort BEFORE the cursor
			if _, err := db.Exec(`INSERT INTO accounts (address, did_address, balance_wei, nonce, account_type)
				VALUES ('0x0000000000000000000000000000000000000001','did:x:1','0','999999',1)`); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// GetAccountsByNonces returns exactly the requested accounts.
func TestAccounts_GetAccountsByNonces(t *testing.T) {
	db := freshDB(t)
	r := thebegateway.NewThebeReader(db, nil, nil)
	addrs := seedAccounts(t, db, 1000)
	recs, err := r.GetAccountsByNonces(context.Background(), []uint64{1, 500, 1000, 5000})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, rec := range recs {
		got[rec.Address] = true
	}
	for _, i := range []int{0, 499, 999} {
		if !got[addrs[i].Hex()] {
			t.Fatalf("nonce %d (%s) missing", i+1, addrs[i].Hex())
		}
	}
	if len(recs) != 3 {
		t.Fatalf("want 3 accounts (nonce 5000 absent), got %d", len(recs))
	}
}

// The three hot account queries are served by an index, not a sequential scan.
// Before this change GetAccount (LOWER(address) = LOWER($1)), the listing
// (ORDER BY LOWER(address)) and GetAccountsByNonces (nonce = ANY) all scanned
// the whole table.
func TestAccounts_QueriesUseIndexes(t *testing.T) {
	db := freshDB(t)
	addrs := seedAccounts(t, db, 20000)
	cases := []struct {
		name, sql string
		args      []any
		index     string
	}{
		{"GetAccount", `SELECT address FROM accounts WHERE LOWER(address) = LOWER($1)`, []any{addrs[7].Hex()}, "idx_accounts_address_lower_leaf"},
		{"ListAccountsAfter", `SELECT address FROM accounts WHERE LOWER(address) > LOWER($1) ORDER BY LOWER(address) ASC, address ASC LIMIT $2`, []any{addrs[7].Hex(), 3000}, "idx_accounts_address_lower_leaf"},
		{"GetAccountsByNonces", `SELECT address FROM accounts WHERE nonce = ANY($1)`, []any{"{1,2,3,4000,19999}"}, "idx_accounts_nonce"},
	}
	for _, c := range cases {
		rows, err := db.Query("EXPLAIN "+c.sql, c.args...)
		if err != nil {
			t.Fatalf("%s explain: %v", c.name, err)
		}
		var plan []string
		for rows.Next() {
			var line string
			_ = rows.Scan(&line)
			plan = append(plan, line)
		}
		rows.Close()
		joined := strings.Join(plan, "\n")
		if !strings.Contains(joined, c.index) || strings.Contains(joined, "Seq Scan on accounts") {
			t.Fatalf("%s is not served by %s:\n%s", c.name, c.index, joined)
		}
		t.Logf("%s → %s", c.name, plan[0])
	}
}

// The leaf listing (state fingerprint) returns exactly the rows the full-row
// keyset listing returns, page for page, with the same leaf values.
func TestAccounts_LeafListingMatchesFullListing(t *testing.T) {
	db := freshDB(t)
	r := thebegateway.NewThebeReader(db, nil, nil)
	ctx := context.Background()
	const n, page = 2503, 100
	seedAccounts(t, db, n)
	if _, err := db.Exec(`UPDATE accounts SET balance_wei = '', tx_nonce = 7, tx_count_sent = 3 WHERE nonce = '5'`); err != nil {
		t.Fatal(err)
	}

	after, pages, rows := "", 0, 0
	for {
		full, err := r.ListAccountsAfter(ctx, after, page)
		if err != nil {
			t.Fatal(err)
		}
		leaves, err := r.ListAccountLeavesAfter(ctx, after, page)
		if err != nil {
			t.Fatal(err)
		}
		if len(full) != len(leaves) {
			t.Fatalf("page %d after %q: full listing %d rows, leaf listing %d", pages, after, len(full), len(leaves))
		}
		if len(full) == 0 {
			break
		}
		for i := range full {
			f, l := full[i], leaves[i]
			if f.Address != l.Address || f.BalanceWei != l.BalanceWei || f.TxNonce != l.TxNonce || f.TxCountSent != l.TxCountSent {
				t.Fatalf("page %d row %d: full %+v, leaf %+v", pages, i, f, l)
			}
		}
		rows += len(full)
		pages++
		after = common.HexToAddress(full[len(full)-1].Address).Hex()
	}
	if rows != n {
		t.Fatalf("listed %d rows, want %d", rows, n)
	}
}

// The leaf listing is an index-only scan on all-visible pages: it never visits
// the heap, which is what made the per-block fingerprint cost one random page
// read per account.
func TestAccounts_LeafListingIsIndexOnly(t *testing.T) {
	db := freshDB(t)
	addrs := seedAccounts(t, db, 20000)
	if _, err := db.Exec("VACUUM ANALYZE accounts"); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query(`EXPLAIN (ANALYZE, COSTS OFF) SELECT address, balance_wei, tx_nonce, tx_count_sent FROM accounts
		WHERE LOWER(address) > LOWER($1) ORDER BY LOWER(address) ASC, address ASC LIMIT $2`, addrs[7].Hex(), 1000)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var line string
		_ = rows.Scan(&line)
		plan = append(plan, line)
	}
	joined := strings.Join(plan, "\n")
	if !strings.Contains(joined, "Index Only Scan using idx_accounts_address_lower_leaf") || !strings.Contains(joined, "Heap Fetches: 0") {
		t.Fatalf("leaf listing is not an index-only scan without heap fetches:\n%s", joined)
	}
	t.Logf("leaf listing → %s", plan[1])
}

// A database created by an earlier build (idx_accounts_address_lower, no leaf
// columns) is upgraded by the startup DDL: the covering index is built, the old
// one dropped, and re-running the DDL changes nothing.
func TestAccounts_StartupDDLReplacesOldAddressIndex(t *testing.T) {
	db := freshDB(t)
	seedAccounts(t, db, 500)
	if _, err := db.Exec(`DROP INDEX idx_accounts_address_lower_leaf;
		CREATE INDEX idx_accounts_address_lower ON accounts(LOWER(address), address);
		ALTER TABLE accounts RESET (autovacuum_vacuum_scale_factor, autovacuum_vacuum_insert_scale_factor)`); err != nil {
		t.Fatal(err)
	}
	indexes := func() map[string]string {
		t.Helper()
		rows, err := db.Query(`SELECT indexname, indexdef FROM pg_indexes WHERE tablename = 'accounts'`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		out := map[string]string{}
		for rows.Next() {
			var name, def string
			if err := rows.Scan(&name, &def); err != nil {
				t.Fatal(err)
			}
			out[name] = def
		}
		return out
	}
	for run := 1; run <= 2; run++ {
		if _, err := db.Exec(thebeprofile.NewJMDNProfile().GetMigration()); err != nil {
			t.Fatalf("run %d: startup DDL: %v", run, err)
		}
		got := indexes()
		if _, ok := got["idx_accounts_address_lower"]; ok {
			t.Fatalf("run %d: old index still present: %v", run, got)
		}
		def, ok := got["idx_accounts_address_lower_leaf"]
		if !ok || !strings.Contains(def, "INCLUDE (balance_wei, tx_nonce, tx_count_sent)") {
			t.Fatalf("run %d: covering index missing or wrong: %q", run, def)
		}
	}
	var opts string
	if err := db.QueryRow(`SELECT array_to_string(reloptions, ',') FROM pg_class WHERE relname = 'accounts'`).Scan(&opts); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(opts, "autovacuum_vacuum_scale_factor=0.01") || !strings.Contains(opts, "autovacuum_vacuum_insert_scale_factor=0.01") {
		t.Fatalf("accounts autovacuum options = %q", opts)
	}
}

// accountIndex is one index on accounts as the startup DDL tests compare it.
type accountIndex struct {
	OID   int64
	Def   string
	Valid bool
}

// accountIndexes lists the indexes on accounts by name.
func accountIndexes(t *testing.T, db *sql.DB) map[string]accountIndex {
	t.Helper()
	rows, err := db.Query(`SELECT c.relname, c.oid::bigint, pg_get_indexdef(i.indexrelid), i.indisvalid
		FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid
		WHERE i.indrelid = 'accounts'::regclass`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]accountIndex{}
	for rows.Next() {
		var name string
		var ix accountIndex
		if err := rows.Scan(&name, &ix.OID, &ix.Def, &ix.Valid); err != nil {
			t.Fatal(err)
		}
		out[name] = ix
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func accountsRelOptions(t *testing.T, db *sql.DB) string {
	t.Helper()
	var opts sql.NullString
	if err := db.QueryRow(`SELECT array_to_string(reloptions, ',') FROM pg_class WHERE oid = 'accounts'::regclass`).Scan(&opts); err != nil {
		t.Fatal(err)
	}
	return opts.String
}

func sameAccountIndexes(a, b map[string]accountIndex) bool {
	if len(a) != len(b) {
		return false
	}
	for name, ix := range a {
		if b[name] != ix {
			return false
		}
	}
	return true
}

// A CREATE INDEX CONCURRENTLY pre-build that failed leaves an INVALID index
// under the name. Startup used to skip it (IF NOT EXISTS) and then drop the old
// index, leaving every LOWER(address) query without a usable index. Now the
// invalid index is dropped and rebuilt, the old one is dropped only after, and
// a second run changes nothing.
func TestAccounts_StartupDDLRebuildsInvalidIndexes(t *testing.T) {
	db := freshDB(t)
	seedAccounts(t, db, 500)
	// A database from before the covering index (old index present) on which
	// the pre-build of the new index failed. Marking it invalid in pg_index
	// needs a superuser DSN (the documented user=postgres is one).
	if _, err := db.Exec(`CREATE INDEX idx_accounts_address_lower ON accounts(LOWER(address), address);
		UPDATE pg_index SET indisvalid = false WHERE indexrelid = 'idx_accounts_address_lower_leaf'::regclass`); err != nil {
		t.Fatalf("set up invalid leaf index (needs a superuser DSN): %v", err)
	}
	// A real failed CONCURRENTLY build of idx_accounts_nonce: UNIQUE on a
	// column every seeded row shares fails and leaves the index INVALID.
	if _, err := db.Exec(`DROP INDEX idx_accounts_nonce`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE UNIQUE INDEX CONCURRENTLY idx_accounts_nonce ON accounts(account_type)`); err == nil {
		t.Fatal("UNIQUE CONCURRENTLY build on a duplicated column succeeded; want it to fail and leave an invalid index")
	}
	before := accountIndexes(t, db)
	for _, name := range []string{"idx_accounts_address_lower_leaf", "idx_accounts_nonce"} {
		if ix, ok := before[name]; !ok || ix.Valid {
			t.Fatalf("setup: %s present=%v valid=%v, want present and invalid", name, ok, ix.Valid)
		}
	}
	if ix, ok := before["idx_accounts_address_lower"]; !ok || !ix.Valid {
		t.Fatalf("setup: old index missing or invalid: %v", before)
	}

	var first map[string]accountIndex
	for run := 1; run <= 2; run++ {
		if _, err := db.Exec(thebeprofile.NewJMDNProfile().GetMigration()); err != nil {
			t.Fatalf("run %d: startup DDL: %v", run, err)
		}
		got := accountIndexes(t, db)
		if _, ok := got["idx_accounts_address_lower"]; ok {
			t.Fatalf("run %d: old index still present: %v", run, got)
		}
		leaf, ok := got["idx_accounts_address_lower_leaf"]
		if !ok || !leaf.Valid || !strings.Contains(leaf.Def, "INCLUDE (balance_wei, tx_nonce, tx_count_sent)") {
			t.Fatalf("run %d: covering index missing, invalid or wrong: %+v", run, leaf)
		}
		nonce, ok := got["idx_accounts_nonce"]
		if !ok || !nonce.Valid || !strings.Contains(nonce.Def, "(nonce)") || strings.Contains(nonce.Def, "UNIQUE") {
			t.Fatalf("run %d: nonce index missing, invalid or wrong: %+v", run, nonce)
		}
		if run == 1 {
			if leaf.OID == before["idx_accounts_address_lower_leaf"].OID || nonce.OID == before["idx_accounts_nonce"].OID {
				t.Fatalf("run 1: invalid index kept its OID, so it was not rebuilt: before %v, after %v", before, got)
			}
			first = got
		} else if !sameAccountIndexes(first, got) {
			t.Fatalf("run 2 changed the indexes (rebuilt or dropped):\nrun 1: %v\nrun 2: %v", first, got)
		}
	}
}

// Re-running the startup DDL on a current database leaves every accounts
// index as it was (same OID, so not rebuilt) and the table options set.
func TestAccounts_StartupDDLIsIdempotent(t *testing.T) {
	db := freshDB(t)
	seedAccounts(t, db, 200)
	before := accountIndexes(t, db)
	for _, name := range []string{"idx_accounts_address_lower_leaf", "idx_accounts_nonce"} {
		if !before[name].Valid {
			t.Fatalf("fresh database: %s missing or invalid: %v", name, before)
		}
	}
	for run := 1; run <= 2; run++ {
		if _, err := db.Exec(thebeprofile.NewJMDNProfile().GetMigration()); err != nil {
			t.Fatalf("run %d: startup DDL: %v", run, err)
		}
		if got := accountIndexes(t, db); !sameAccountIndexes(before, got) {
			t.Fatalf("run %d changed the indexes:\nbefore: %v\nafter:  %v", run, before, got)
		}
	}
	if opts := accountsRelOptions(t, db); !strings.Contains(opts, "autovacuum_vacuum_scale_factor=0.01") {
		t.Fatalf("accounts autovacuum options = %q", opts)
	}
}

// A session holding a lock on accounts (here an open transaction that read
// it) makes the startup DDL fail with lock_not_available after lock_timeout
// instead of hanging startup, and the whole migration rolls back. With -short
// the 30 s production timeout is swapped for 2 s to keep the test fast; the
// unit test TestStartupMigration_LockTimeoutIsFirstStatement pins the value.
func TestAccounts_StartupDDLLockTimeoutRollsBack(t *testing.T) {
	db := freshDB(t)
	seedAccounts(t, db, 200)
	// Pre-upgrade state, plus changes the migration undoes BEFORE it reaches
	// the blocked DROP INDEX (it recreates idx_accounts_updated_at and sets
	// the autovacuum options), so the check below shows they were rolled back.
	if _, err := db.Exec(`DROP INDEX idx_accounts_address_lower_leaf;
		DROP INDEX idx_accounts_updated_at;
		CREATE INDEX idx_accounts_address_lower ON accounts(LOWER(address), address);
		ALTER TABLE accounts RESET (autovacuum_vacuum_scale_factor, autovacuum_vacuum_insert_scale_factor)`); err != nil {
		t.Fatal(err)
	}
	before := accountIndexes(t, db)
	beforeOpts := accountsRelOptions(t, db)

	migration := thebeprofile.NewJMDNProfile().GetMigration()
	timeout := 30 * time.Second
	if testing.Short() {
		const prod = "SET LOCAL lock_timeout = '30s';"
		if n := strings.Count(migration, prod); n != 1 {
			t.Fatalf("migration has %d copies of %q, want 1", n, prod)
		}
		migration = strings.Replace(migration, prod, "SET LOCAL lock_timeout = '2s';", 1)
		timeout = 2 * time.Second
	}

	ctx := context.Background()
	holder, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback() }()
	if _, err := holder.ExecContext(ctx, `LOCK TABLE accounts IN ACCESS SHARE MODE`); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	_, err = db.ExecContext(ctx, migration)
	elapsed := time.Since(start)
	var pqErr *pq.Error
	if !errors.As(err, &pqErr) || pqErr.Code != pqerror.LockNotAvailable {
		t.Fatalf("startup DDL under a held lock: want lock_not_available (55P03), got %v", err)
	}
	if elapsed < timeout-100*time.Millisecond || elapsed > timeout+30*time.Second {
		t.Fatalf("startup DDL failed after %s; want about lock_timeout (%s)", elapsed, timeout)
	}
	if hint := DB_OPs.StartupMigrationHint(fmt.Errorf("thebedb: profile migration: %w", err)); hint == "" {
		t.Fatalf("no startup hint for %v", err)
	}
	t.Logf("startup DDL failed after %s: %v (where: %s)", elapsed.Round(time.Millisecond), err, pqErr.Where)

	if got := accountIndexes(t, db); !sameAccountIndexes(before, got) {
		t.Fatalf("failed migration changed the indexes (not rolled back):\nbefore: %v\nafter:  %v", before, got)
	}
	if opts := accountsRelOptions(t, db); opts != beforeOpts {
		t.Fatalf("failed migration changed accounts options (not rolled back): %q -> %q", beforeOpts, opts)
	}

	// Once the lock is released the same migration completes.
	if err := holder.Rollback(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, migration); err != nil {
		t.Fatalf("startup DDL after the lock was released: %v", err)
	}
	got := accountIndexes(t, db)
	if _, ok := got["idx_accounts_address_lower"]; ok {
		t.Fatalf("old index still present: %v", got)
	}
	for _, name := range []string{"idx_accounts_address_lower_leaf", "idx_accounts_updated_at"} {
		if !got[name].Valid {
			t.Fatalf("%s missing or invalid after the retry: %v", name, got)
		}
	}
}
