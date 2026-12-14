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
	db := newTestDB(t)
	if _, err := db.Exec(thebeprofile.NewJMDNProfile().GetMigration()); err != nil {
		t.Fatalf("apply startup DDL: %v", err)
	}
	return db
}

// newTestDB creates an empty database, dropped at test end.
func newTestDB(t *testing.T) *sql.DB {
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

// startupMigration returns the startup DDL and its lock timeout. With -short
// the 30 s production timeout is swapped for 2 s to keep the tests fast; the
// unit test TestStartupMigration_LockTimeoutIsFirstStatement pins the value.
func startupMigration(t *testing.T) (string, time.Duration) {
	t.Helper()
	migration := thebeprofile.NewJMDNProfile().GetMigration()
	if !testing.Short() {
		return migration, 30 * time.Second
	}
	const prod = "SET LOCAL lock_timeout = '30s';"
	if n := strings.Count(migration, prod); n != 1 {
		t.Fatalf("migration has %d copies of %q, want 1", n, prod)
	}
	return strings.Replace(migration, prod, "SET LOCAL lock_timeout = '2s';", 1), 2 * time.Second
}

// setUpPreUpgrade puts a current database back into the state the migration
// changes on an upgrade boot: the covering index missing and the old one
// present, idx_accounts_updated_at missing, the accounts autovacuum options
// unset, trg_accounts_updated_at missing, a unique key on blocks.block_hash
// (dropped by the migration) and no transactions.chain_id column.
func setUpPreUpgrade(t *testing.T, db *sql.DB) {
	t.Helper()
	if _, err := db.Exec(`DROP INDEX idx_accounts_address_lower_leaf;
		DROP INDEX idx_accounts_updated_at;
		CREATE INDEX idx_accounts_address_lower ON accounts(LOWER(address), address);
		ALTER TABLE accounts RESET (autovacuum_vacuum_scale_factor, autovacuum_vacuum_insert_scale_factor);
		DROP TRIGGER trg_accounts_updated_at ON accounts;
		ALTER TABLE blocks ADD CONSTRAINT blocks_block_hash_key UNIQUE (block_hash);
		ALTER TABLE transactions DROP COLUMN chain_id`); err != nil {
		t.Fatal(err)
	}
}

// schemaState is what setUpPreUpgrade changes, as the migration leaves it.
type schemaState struct {
	Indexes        map[string]accountIndex
	AccountsOpts   string
	AccountsTrig   bool
	BlocksHashKey  bool
	TxnChainIDCol  bool
	AccountsRowCnt int
}

func readSchemaState(t *testing.T, db *sql.DB) schemaState {
	t.Helper()
	s := schemaState{Indexes: accountIndexes(t, db), AccountsOpts: accountsRelOptions(t, db)}
	if err := db.QueryRow(`SELECT
		EXISTS (SELECT 1 FROM pg_trigger WHERE tgrelid = 'accounts'::regclass AND tgname = 'trg_accounts_updated_at'),
		EXISTS (SELECT 1 FROM pg_constraint WHERE conrelid = 'blocks'::regclass AND conname = 'blocks_block_hash_key'),
		EXISTS (SELECT 1 FROM pg_attribute WHERE attrelid = 'transactions'::regclass AND attname = 'chain_id' AND NOT attisdropped),
		(SELECT count(*) FROM accounts)`).Scan(&s.AccountsTrig, &s.BlocksHashKey, &s.TxnChainIDCol, &s.AccountsRowCnt); err != nil {
		t.Fatal(err)
	}
	return s
}

func sameSchemaState(a, b schemaState) bool {
	return sameAccountIndexes(a.Indexes, b.Indexes) && a.AccountsOpts == b.AccountsOpts && a.AccountsTrig == b.AccountsTrig &&
		a.BlocksHashKey == b.BlocksHashKey && a.TxnChainIDCol == b.TxnChainIDCol && a.AccountsRowCnt == b.AccountsRowCnt
}

// holdLock opens a transaction holding mode on table, as an idle-in-transaction
// reader, a long query or pg_dump would. The lock is released at test end or
// by rolling back the returned transaction.
func holdLock(t *testing.T, db *sql.DB, table, mode string) *sql.Tx {
	t.Helper()
	holder, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = holder.Rollback() })
	if _, err := holder.Exec(fmt.Sprintf(`LOCK TABLE %s IN %s MODE`, table, mode)); err != nil {
		t.Fatal(err)
	}
	return holder
}

// runBlockedMigration runs the startup DDL and checks it fails with
// lock_not_available after about timeout, at a statement whose context
// contains wantWhere. It returns the WAL the server wrote meanwhile
// (server-wide, so other sessions' writes count too).
func runBlockedMigration(t *testing.T, db *sql.DB, migration string, timeout time.Duration, wantWhere string) (walBytes int64) {
	t.Helper()
	var before string
	if err := db.QueryRow(`SELECT pg_current_wal_lsn()::text`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err := db.Exec(migration)
	elapsed := time.Since(start)
	var pqErr *pq.Error
	if !errors.As(err, &pqErr) || pqErr.Code != pqerror.LockNotAvailable {
		t.Fatalf("startup DDL under a held lock: want lock_not_available (55P03), got %v", err)
	}
	if !strings.Contains(pqErr.Where, wantWhere) {
		t.Fatalf("startup DDL failed at %q, want a statement containing %q", pqErr.Where, wantWhere)
	}
	if elapsed < timeout-100*time.Millisecond || elapsed > timeout+30*time.Second {
		t.Fatalf("startup DDL failed after %s; want about lock_timeout (%s)", elapsed, timeout)
	}
	if hint := DB_OPs.StartupMigrationHint(fmt.Errorf("thebedb: profile migration: %w", err)); hint == "" {
		t.Fatalf("no startup hint for %v", err)
	}
	if err := db.QueryRow(`SELECT pg_wal_lsn_diff(pg_current_wal_lsn(), $1::pg_lsn)::bigint`, before).Scan(&walBytes); err != nil {
		t.Fatal(err)
	}
	t.Logf("startup DDL failed after %s, %d bytes of WAL: %v (where: %s)", elapsed.Round(time.Millisecond), walBytes, err, strings.Join(strings.Fields(pqErr.Where), " "))
	return walBytes
}

// Any failure in the startup DDL rolls back every statement before it. To
// show that for a lock timeout late in the batch, after the index builds, the
// accounts ALTER, the trigger DDL and the blocks / transactions ALTERs have
// run, the test appends one more lock wait, on a table only the test uses,
// and holds a lock on that table. (A lock on a jmdn table now makes the batch
// fail at its first statement, the up-front LOCK block, before anything has
// run: TestAccounts_StartupDDLFailsBeforeBuildWhenBlocked.) Nothing that
// setUpPreUpgrade set up may have changed, and once the lock is released the
// unmodified migration applies all of it.
func TestAccounts_StartupDDLLockTimeoutRollsBack(t *testing.T) {
	db := freshDB(t)
	seedAccounts(t, db, 200)
	setUpPreUpgrade(t, db)
	if _, err := db.Exec(`CREATE TABLE zz_late_lock (id int)`); err != nil {
		t.Fatal(err)
	}
	before := readSchemaState(t, db)

	migration, timeout := startupMigration(t)
	holder := holdLock(t, db, "zz_late_lock", "ACCESS SHARE")
	late := migration + "\nDO $late$ BEGIN LOCK TABLE zz_late_lock IN ACCESS EXCLUSIVE MODE; END $late$;"
	runBlockedMigration(t, db, late, timeout, `LOCK TABLE zz_late_lock IN ACCESS EXCLUSIVE MODE`)

	if got := readSchemaState(t, db); !sameSchemaState(before, got) {
		t.Fatalf("failed migration changed the schema (not rolled back):\nbefore: %+v\nafter:  %+v", before, got)
	}

	// The same batch, once the lock is released, applies every change the
	// failed attempt had made before it failed.
	if err := holder.Rollback(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(late); err != nil {
		t.Fatalf("startup DDL after the lock was released: %v", err)
	}
	got := readSchemaState(t, db)
	if _, ok := got.Indexes["idx_accounts_address_lower"]; ok {
		t.Fatalf("old index still present: %v", got.Indexes)
	}
	for _, name := range []string{"idx_accounts_address_lower_leaf", "idx_accounts_updated_at"} {
		if !got.Indexes[name].Valid {
			t.Fatalf("%s missing or invalid after the retry: %v", name, got.Indexes)
		}
	}
	if !strings.Contains(got.AccountsOpts, "autovacuum_vacuum_scale_factor=0.01") || !got.AccountsTrig || got.BlocksHashKey || !got.TxnChainIDCol {
		t.Fatalf("retry did not apply every change: %+v", got)
	}
}

// A session holding only ACCESS SHARE on a jmdn table (an idle-in-transaction
// reader, a long SELECT, pg_dump) does not block CREATE INDEX, but blocks the
// ACCESS EXCLUSIVE statements after it. The migration takes those locks
// first, so a blocked attempt fails at the LOCK block, before it builds the
// covering index: the error's context is the LOCK statement (the second
// statement; only SET LOCAL runs before it) and the schema is unchanged. The
// WAL written during each attempt is logged for information only: it is
// counted server-wide, so other sessions on a shared test server add to it.
// A reader of a contract table does not block it (the batch takes only SHARE
// there).
func TestAccounts_StartupDDLFailsBeforeBuildWhenBlocked(t *testing.T) {
	db := freshDB(t)
	// Enough rows that the logged WAL of a build (several MB) stands out from
	// that of a blocked attempt.
	if _, err := db.Exec(`INSERT INTO accounts (address, did_address, balance_wei, nonce, account_type)
		SELECT '0x' || lpad(to_hex(g), 40, '0'), 'did:jmdt:test:' || g, (g * 7)::text, g::text, 1
		  FROM generate_series(1, 50000) g`); err != nil {
		t.Fatal(err)
	}
	setUpPreUpgrade(t, db)
	var oldIdxBytes int64
	if err := db.QueryRow(`SELECT pg_relation_size('idx_accounts_address_lower')`).Scan(&oldIdxBytes); err != nil {
		t.Fatal(err)
	}
	migration, timeout := startupMigration(t)

	for _, table := range []string{"accounts", "blocks"} {
		t.Run("reader on "+table, func(t *testing.T) {
			before := readSchemaState(t, db)
			holder := holdLock(t, db, table, "ACCESS SHARE")
			// Two attempts, as two retries would make.
			for attempt := 1; attempt <= 2; attempt++ {
				wal := runBlockedMigration(t, db, migration, timeout, "LOCK TABLE "+table+" IN ACCESS EXCLUSIVE MODE")
				t.Logf("attempt %d: %d bytes of WAL server-wide (informational; a covering-index build writes more than the old index's %d bytes)", attempt, wal, oldIdxBytes)
			}
			if got := readSchemaState(t, db); !sameSchemaState(before, got) {
				t.Fatalf("blocked migration changed the schema:\nbefore: %+v\nafter:  %+v", before, got)
			}
			if err := holder.Rollback(); err != nil {
				t.Fatal(err)
			}
		})
	}

	t.Run("reader on contracts does not block", func(t *testing.T) {
		holdLock(t, db, "contracts", "ACCESS SHARE")
		holdLock(t, db, "contract_receipts", "ACCESS SHARE")
		var before string
		if err := db.QueryRow(`SELECT pg_current_wal_lsn()::text`).Scan(&before); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(migration); err != nil {
			t.Fatalf("startup DDL with readers on the contract tables: %v", err)
		}
		var wal int64
		if err := db.QueryRow(`SELECT pg_wal_lsn_diff(pg_current_wal_lsn(), $1::pg_lsn)::bigint`, before).Scan(&wal); err != nil {
			t.Fatal(err)
		}
		t.Logf("successful upgrade migration (covering-index build included): %d bytes of WAL; old index %d bytes", wal, oldIdxBytes)
		if !readSchemaState(t, db).Indexes["idx_accounts_address_lower_leaf"].Valid {
			t.Fatal("covering index not built")
		}
	})
}

// openAsNewRole creates a login role that is not a superuser and not in
// pg_read_all_stats (like jmdn's role on a local install), with every
// privilege on the tables in db's database, and returns a connection to that
// database as the role. The role is dropped at test end. Creating it needs a
// superuser (or CREATEROLE) DSN.
func openAsNewRole(t *testing.T, db *sql.DB) *sql.DB {
	t.Helper()
	var dbName string
	if err := db.QueryRow(`SELECT current_database()`).Scan(&dbName); err != nil {
		t.Fatal(err)
	}
	role := fmt.Sprintf("jmdn_pgtest_%d", time.Now().UnixNano())
	password := fmt.Sprintf("pw%d", time.Now().UnixNano())
	if _, err := db.Exec(fmt.Sprintf(`CREATE ROLE %s LOGIN PASSWORD '%s'`, role, password)); err != nil {
		t.Fatalf("create test role (needs a superuser DSN): %v", err)
	}
	t.Cleanup(func() { _, _ = db.Exec(`DROP OWNED BY ` + role + `; DROP ROLE IF EXISTS ` + role) })
	if _, err := db.Exec(`GRANT ALL ON ALL TABLES IN SCHEMA public TO ` + role); err != nil {
		t.Fatal(err)
	}
	base := strings.TrimSpace(os.Getenv("JMDN_TEST_PG_DSN"))
	roleDB, err := sql.Open("postgres", base+" dbname="+dbName+" user="+role+" password="+password)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = roleDB.Close() })
	var ok bool
	if err := roleDB.QueryRow(`SELECT current_user = $1 AND NOT rolsuper FROM pg_roles WHERE rolname = current_user`, role).Scan(&ok); err != nil || !ok {
		t.Fatalf("connect as test role %s: not connected as that role, or it is a superuser (err %v)", role, err)
	}
	return roleDB
}

// waitForIndexBuild waits until an index build on table in db's database
// reports phase (pg_stat_progress_create_index; db must be allowed to see its
// relid, e.g. a superuser).
func waitForIndexBuild(t *testing.T, db *sql.DB, table, phase string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	last := ""
	for {
		var got string
		err := db.QueryRow(`SELECT phase FROM pg_stat_progress_create_index
			WHERE relid = $1::regclass AND datname = current_database()`, table).Scan(&got)
		switch {
		case err == nil:
			if got == phase {
				return
			}
			last = got
		case !errors.Is(err, sql.ErrNoRows):
			t.Fatal(err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("index build on %s did not reach phase %q (last seen %q)", table, phase, last)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// An operator's CREATE INDEX CONCURRENTLY on accounts (the documented
// pre-build) holds SHARE UPDATE EXCLUSIVE on it for the whole build and, in
// its later phases, waits for every transaction with an older snapshot to
// end. A startup attempt waiting for its lock on accounts holds such a
// snapshot, so the two deadlocked and Postgres cancelled the build (40P01),
// leaving an INVALID index that the migration then rebuilt write-blocking.
// The LOCK block now checks for a running index build first and fails at
// once with 55P03, and the retry starts jmdn once the build is done.
//
// The build is held in its first wait by a writer, released 1 s after the
// attempt starts (an attempt that waited for its lock would then be in the
// deadlock), or in its last wait by a session holding an old snapshot. The
// attempt runs as the superuser and as a role that Postgres hides the build's
// relid from (jmdn's role on a local install). Then the build completes with
// a valid index, and the migration succeeds and keeps that index. The same
// holds for a table of the block's SHARE loop (contracts: SHARE conflicts with
// the build's SHARE UPDATE EXCLUSIVE too).
func TestAccounts_StartupDDLDoesNotWaitOnIndexBuild(t *testing.T) {
	migration, timeout := startupMigration(t)
	const (
		writerHolds   = "waiting for writers before build"
		snapshotHolds = "waiting for old snapshots"
		leafIndex     = "idx_accounts_address_lower_leaf"
	)
	for _, tc := range []struct {
		name         string
		table        string
		index        string // built CONCURRENTLY
		phase        string // where the build is held
		unprivileged bool
	}{
		{"writer holds the build, superuser", "accounts", leafIndex, writerHolds, false},
		{"writer holds the build, unprivileged role", "accounts", leafIndex, writerHolds, true},
		{"old snapshot holds the build, superuser", "accounts", leafIndex, snapshotHolds, false},
		{"old snapshot holds the build, unprivileged role", "accounts", leafIndex, snapshotHolds, true},
		{"build on contracts, unprivileged role", "contracts", "zz_contracts_name", snapshotHolds, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := freshDB(t)
			if _, err := db.Exec(`INSERT INTO accounts (address, did_address, balance_wei, nonce, account_type)
				SELECT '0x' || lpad(to_hex(g), 40, '0'), 'did:jmdt:test:' || g, (g * 7)::text, g::text, 1
				  FROM generate_series(1, 20000) g`); err != nil {
				t.Fatal(err)
			}
			// Upgrade state: the covering index is missing (the operator is
			// pre-building it) and the old index is still there.
			if _, err := db.Exec(`DROP INDEX idx_accounts_address_lower_leaf;
				CREATE INDEX idx_accounts_address_lower ON accounts(LOWER(address), address)`); err != nil {
				t.Fatal(err)
			}
			migDB := db
			if tc.unprivileged {
				migDB = openAsNewRole(t, db)
			}

			ctx := context.Background()
			var holder *sql.Tx
			if tc.phase == writerHolds {
				holder = holdLock(t, db, tc.table, "ROW EXCLUSIVE")
			} else {
				var err error
				holder, err = db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = holder.Rollback() })
				if _, err := holder.Exec(`SELECT 1`); err != nil { // takes the transaction snapshot
					t.Fatal(err)
				}
			}

			cicConn, err := db.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			cicCtx, cancelCIC := context.WithCancel(ctx)
			cicDone := make(chan error, 1)
			go func() {
				_, err := cicConn.ExecContext(cicCtx, map[string]string{
					leafIndex:           `CREATE INDEX CONCURRENTLY idx_accounts_address_lower_leaf ON accounts(LOWER(address), address) INCLUDE (balance_wei, tx_nonce, tx_count_sent)`,
					"zz_contracts_name": `CREATE INDEX CONCURRENTLY zz_contracts_name ON contracts(name)`,
				}[tc.index])
				cicDone <- err
			}()
			// On an early failure, end the blocker and the build before
			// closing the build's connection (Close waits for its query).
			t.Cleanup(func() {
				_ = holder.Rollback()
				cancelCIC()
				select {
				case <-cicDone:
				case <-time.After(30 * time.Second):
				}
				_ = cicConn.Close()
			})
			waitForIndexBuild(t, db, tc.table, tc.phase)

			released := make(chan struct{})
			if tc.phase == writerHolds {
				time.AfterFunc(time.Second, func() { _ = holder.Rollback(); close(released) })
			}
			start := time.Now()
			_, err = migDB.Exec(migration)
			elapsed := time.Since(start)
			var pqErr *pq.Error
			if !errors.As(err, &pqErr) || pqErr.Code != pqerror.LockNotAvailable {
				// nil: it waited, the build was cancelled in the deadlock and
				// the migration built the index itself.
				t.Fatalf("startup DDL during an index build (after %s): want lock_not_available (55P03), got %v", elapsed.Round(time.Millisecond), err)
			}
			wantMsg := "jmdn migration: a CREATE INDEX (or REINDEX) is in progress on table " + tc.table + " (pid "
			if !strings.HasPrefix(pqErr.Message, wantMsg) || !strings.Contains(pqErr.Where, "at RAISE") {
				t.Fatalf("startup DDL failed with %q at %q; want %q... raised by the LOCK block", pqErr.Message, pqErr.Where, wantMsg)
			}
			if elapsed > timeout/2 {
				t.Fatalf("startup DDL failed after %s; want at once, not after waiting (lock_timeout %s)", elapsed, timeout)
			}
			hint := DB_OPs.StartupMigrationHint(fmt.Errorf("thebedb: profile migration: %w", err))
			for _, want := range []string{"index build is running", "table " + tc.table + " (pid", "pg_stat_progress_create_index", "retries on its own"} {
				if !strings.Contains(hint, want) {
					t.Errorf("hint lacks %q: %s", want, hint)
				}
			}
			t.Logf("startup DDL failed after %s: %v (detail: %s)", elapsed.Round(time.Millisecond), err, pqErr.Detail)

			if tc.phase == writerHolds {
				<-released
			} else if err := holder.Rollback(); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-cicDone:
				cicDone <- err // for the cleanup
				if err != nil {
					t.Fatalf("CREATE INDEX CONCURRENTLY failed (cancelled by the startup attempt?): %v", err)
				}
			case <-time.After(60 * time.Second):
				t.Fatal("CREATE INDEX CONCURRENTLY did not finish within 60 s of its blocker ending")
			}
			var built accountIndex
			if err := db.QueryRow(`SELECT c.oid::bigint, pg_get_indexdef(i.indexrelid), i.indisvalid
				FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid WHERE c.relname = $1`, tc.index).Scan(&built.OID, &built.Def, &built.Valid); err != nil || !built.Valid {
				t.Fatalf("index %s built CONCURRENTLY is missing or INVALID: %+v (err %v)", tc.index, built, err)
			}

			// The next attempt (jmdn's retry) succeeds and keeps that index.
			// It runs as the owner of the tables, as jmdn's role is (the test
			// role owns none, and DROP INDEX needs the owner).
			if _, err := db.Exec(migration); err != nil {
				t.Fatalf("startup DDL after the build: %v", err)
			}
			if tc.table != "accounts" {
				return
			}
			got := accountIndexes(t, db)
			if leaf := got[leafIndex]; leaf != built {
				t.Fatalf("startup DDL rebuilt the index built CONCURRENTLY: before %+v, after %+v", built, leaf)
			}
			if _, ok := got["idx_accounts_address_lower"]; ok {
				t.Fatalf("old index still present after the startup DDL: %v", got)
			}
		})
	}
}

// lockConflicts lists, for each table lock mode, the modes it conflicts with
// (PostgreSQL docs, "Table-Level Locks").
var lockConflicts = map[string][]string{
	"AccessShareLock":          {"AccessExclusiveLock"},
	"RowShareLock":             {"ExclusiveLock", "AccessExclusiveLock"},
	"RowExclusiveLock":         {"ShareLock", "ShareRowExclusiveLock", "ExclusiveLock", "AccessExclusiveLock"},
	"ShareUpdateExclusiveLock": {"ShareUpdateExclusiveLock", "ShareLock", "ShareRowExclusiveLock", "ExclusiveLock", "AccessExclusiveLock"},
	"ShareLock":                {"RowExclusiveLock", "ShareUpdateExclusiveLock", "ShareRowExclusiveLock", "ExclusiveLock", "AccessExclusiveLock"},
	"ShareRowExclusiveLock":    {"RowExclusiveLock", "ShareUpdateExclusiveLock", "ShareLock", "ShareRowExclusiveLock", "ExclusiveLock", "AccessExclusiveLock"},
	"ExclusiveLock":            {"RowShareLock", "RowExclusiveLock", "ShareUpdateExclusiveLock", "ShareLock", "ShareRowExclusiveLock", "ExclusiveLock", "AccessExclusiveLock"},
	"AccessExclusiveLock":      {"AccessShareLock", "RowShareLock", "RowExclusiveLock", "ShareUpdateExclusiveLock", "ShareLock", "ShareRowExclusiveLock", "ExclusiveLock", "AccessExclusiveLock"},
}

// lockCovers reports whether holding mode `held` means a later request for
// `want` cannot wait on another session: every mode that conflicts with want
// also conflicts with held, so a session holding it would have blocked held.
func lockCovers(held, want string) bool {
	set := map[string]bool{}
	for _, m := range lockConflicts[held] {
		set[m] = true
	}
	for _, m := range lockConflicts[want] {
		if !set[m] {
			return false
		}
	}
	return len(lockConflicts[want]) > 0
}

// tableLocksAfter runs sql in a transaction and returns the table locks this
// session then holds in the public schema (table -> modes), then rolls back.
func tableLocksAfter(t *testing.T, db *sql.DB, sqlText string) map[string][]string {
	t.Helper()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(sqlText); err != nil {
		t.Fatalf("run in a transaction: %v", err)
	}
	rows, err := tx.Query(`SELECT c.relname, l.mode FROM pg_locks l JOIN pg_class c ON c.oid = l.relation
		WHERE l.pid = pg_backend_pid() AND l.locktype = 'relation' AND l.granted
		  AND c.relkind IN ('r', 'p') AND c.relnamespace = 'public'::regnamespace`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string][]string{}
	for rows.Next() {
		var rel, mode string
		if err := rows.Scan(&rel, &mode); err != nil {
			t.Fatal(err)
		}
		out[rel] = append(out[rel], mode)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// The up-front LOCK block takes, on every table the batch locks, a mode that
// covers every lock the rest of the batch takes there, so no statement after
// it can wait on another session. Checked on an upgrade boot (the most DDL)
// and on a current database. On a database without the tables it locks
// nothing (fresh install).
func TestAccounts_StartupDDLLocksUpFront(t *testing.T) {
	migration := thebeprofile.NewJMDNProfile().GetMigration()
	const endMarker = "$jmdn_lock$;"
	end := strings.Index(migration, endMarker)
	if end < 0 {
		t.Fatalf("migration has no %q (the up-front LOCK block)", endMarker)
	}
	prefix := migration[:end+len(endMarker)]

	check := func(t *testing.T, db *sql.DB) {
		t.Helper()
		all := tableLocksAfter(t, db, migration)
		upFront := tableLocksAfter(t, db, prefix)
		t.Logf("whole batch: %v", all)
		t.Logf("LOCK block:  %v", upFront)
		for rel, modes := range all {
			if len(upFront[rel]) != 1 {
				t.Errorf("%s: the batch locks it (%v) but the LOCK block holds %v, want one mode", rel, modes, upFront[rel])
				continue
			}
			for _, m := range modes {
				if !lockCovers(upFront[rel][0], m) {
					t.Errorf("%s: the batch later takes %s, which the LOCK block's %s does not cover", rel, m, upFront[rel][0])
				}
			}
		}
		for rel := range upFront {
			if _, ok := all[rel]; !ok {
				t.Errorf("%s: locked up front but not by the batch", rel)
			}
		}
		want := map[string]string{
			"accounts": "AccessExclusiveLock", "blocks": "AccessExclusiveLock", "snapshots": "AccessExclusiveLock",
			"transactions": "AccessExclusiveLock", "zk_proofs": "AccessExclusiveLock", "l1_finality": "AccessExclusiveLock",
			"contract_receipts": "ShareLock", "contracts": "ShareLock",
		}
		if len(upFront) != len(want) {
			t.Errorf("LOCK block locked %v, want %v", upFront, want)
		}
		for rel, mode := range want {
			if got := upFront[rel]; len(got) != 1 || got[0] != mode {
				t.Errorf("LOCK block: %s locked %v, want %s", rel, got, mode)
			}
		}
	}

	t.Run("upgrade boot", func(t *testing.T) {
		db := freshDB(t)
		seedAccounts(t, db, 100)
		setUpPreUpgrade(t, db)
		check(t, db)
	})
	t.Run("current database", func(t *testing.T) {
		check(t, freshDB(t))
	})
	t.Run("fresh database", func(t *testing.T) {
		db := newTestDB(t)
		if locks := tableLocksAfter(t, db, prefix); len(locks) != 0 {
			t.Fatalf("LOCK block on an empty database locked %v, want nothing", locks)
		}
		if _, err := db.Exec(migration); err != nil {
			t.Fatalf("startup DDL on an empty database: %v", err)
		}
	})
}
