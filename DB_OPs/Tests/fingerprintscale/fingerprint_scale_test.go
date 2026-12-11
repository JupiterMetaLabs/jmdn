//go:build applygate

// Package fingerprintscale_test measures the per-block state-fingerprint scan
// (DB_OPs.ComputeAccountStateFingerprintV1) against a real Postgres accounts
// table of mainnet size. The fingerprint runs on every applied block when
// contract execution is enabled (the default), so its cost is a fixed
// per-block floor that grows with the number of accounts.
//
//	APPLYGATE_PG_DSN="host=127.0.0.1 user=postgres sslmode=disable" \
//	FP_SCALE_N=4500000 FP_SCALE_DB=fpscale \
//	  go test -tags applygate ./DB_OPs/Tests/fingerprintscale/ -run TestFingerprintScale -v -timeout 60m
//
// FP_SCALE_DB names a database that is kept between runs (seeded once); when it
// is unset a fresh database is created and dropped. FP_SCALE_N defaults to
// 100000 accounts.
package fingerprintscale_test

import (
	"context"
	"database/sql"
	"fmt"
	"math/big"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	_ "github.com/lib/pq"

	"gossipnode/DB_OPs"
	"gossipnode/DB_OPs/backend"
	"gossipnode/DB_OPs/thebegateway"
	"gossipnode/DB_OPs/thebeprofile"
	"gossipnode/consensushash"
	"gossipnode/internal/applygate"
)

func scaleN(t *testing.T) int {
	t.Helper()
	n := 100000
	if v := strings.TrimSpace(os.Getenv("FP_SCALE_N")); v != "" {
		parsed, err := strconv.Atoi(v)
		if err != nil || parsed <= 0 {
			t.Fatalf("FP_SCALE_N=%q: not a positive integer", v)
		}
		n = parsed
	}
	return n
}

// openScaleDB returns a database holding the JMDN schema and at least n
// accounts in random address order (insertion order is unrelated to the
// LOWER(address) listing order, as on a live node).
func openScaleDB(t *testing.T, n int) *sql.DB {
	t.Helper()
	base := strings.TrimSpace(os.Getenv("APPLYGATE_PG_DSN"))
	var dsn string
	if name := strings.TrimSpace(os.Getenv("FP_SCALE_DB")); name != "" && base != "" {
		admin, err := sql.Open("postgres", base+" dbname=postgres")
		if err != nil {
			t.Fatal(err)
		}
		var exists bool
		if err := admin.QueryRow(`SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)`, name).Scan(&exists); err != nil {
			t.Fatal(err)
		}
		if !exists {
			if _, err := admin.Exec("CREATE DATABASE " + name); err != nil {
				t.Fatal(err)
			}
		}
		_ = admin.Close()
		dsn = base + " dbname=" + name
	} else {
		dsn = applygate.FreshPGDatabase(t)
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	if _, err := db.ExecContext(ctx, thebeprofile.NewJMDNProfile().GetMigration()); err != nil {
		t.Fatalf("migration: %v", err)
	}
	var have int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM accounts`).Scan(&have); err != nil {
		t.Fatal(err)
	}
	if have < n {
		start := time.Now()
		const batch = 500000
		for from := have; from < n; from += batch {
			to := from + batch
			if to > n {
				to = n
			}
			// Addresses: 40 hex chars from two md5s of the row number; balances,
			// nonces and counters vary per row. ON CONFLICT keeps re-runs idempotent.
			if _, err := db.ExecContext(ctx, `
				INSERT INTO accounts (address, did_address, balance_wei, nonce, tx_nonce, tx_count_sent, account_type, metadata, created_at, updated_at)
				SELECT a, 'did:jmdt:metamask:' || a, (g * 7919)::text || '000000000000', g::text, g % 17, g % 13, 1, '{}'::jsonb, NOW(), NOW()
				FROM (
					SELECT g, '0x' || substr(md5(g::text) || md5('x' || g::text), 1, 40) AS a
					FROM generate_series($1::bigint, $2::bigint) AS g
				) s
				ON CONFLICT DO NOTHING`, from+1, to); err != nil {
				t.Fatalf("seed rows %d..%d: %v", from+1, to, err)
			}
		}
		if _, err := db.ExecContext(ctx, `VACUUM ANALYZE accounts`); err != nil {
			t.Fatalf("vacuum: %v", err)
		}
		t.Logf("seeded %d accounts in %s", n-have, time.Since(start).Round(time.Millisecond))
	}
	return db
}

// fullRowFingerprintV1 is ComputeAccountStateFingerprintV1 as it was before
// the leaf-only listing: full account rows through ListAccountsPaginatedFrom,
// the leaf address from common.Address.Hex(). The reference the leaf scan must
// match byte for byte.
func fullRowFingerprintV1(fold func(*consensushash.StateFingerprinterV1) error) (string, error) {
	const pageSize = 1000
	f := consensushash.NewStateFingerprinterV1()
	var lastKey []byte
	for {
		accs, nextKey, err := DB_OPs.ListAccountsPaginatedFrom(nil, pageSize, lastKey, "")
		if err != nil {
			return "", err
		}
		if len(accs) == 0 {
			break
		}
		for _, acc := range accs {
			if acc == nil {
				continue
			}
			f.FoldAccount(consensushash.AccountLeaf{
				Address:     acc.Address.Hex(),
				Balance:     acc.Balance,
				TxNonce:     acc.TxNonce,
				TxCountSent: acc.TxCountSent,
			})
		}
		if nextKey == nil || len(accs) < pageSize {
			break
		}
		lastKey = nextKey
	}
	if fold != nil {
		if err := fold(f); err != nil {
			return "", err
		}
	}
	return f.Sum().Hex(), nil
}

func installReader(t *testing.T, db *sql.DB) {
	t.Helper()
	reader := thebegateway.NewThebeReader(db, nil, nil)
	DB_OPs.SetGlobalHandle(backend.NewComposite(backend.New(nil, reader, nil), nil))
	t.Cleanup(func() {
		DB_OPs.SetGlobalHandle(nil)
		DB_OPs.SetContractFoldHook(nil)
	})
}

// The consensus fingerprint computed from the leaf-only listing equals the
// full-row computation it replaced, over accounts that exercise every leaf
// field and both stored address forms, across several listing pages, with and
// without the contract fold.
func TestFingerprintLeafScanMatchesFullRowScan(t *testing.T) {
	db, err := sql.Open("postgres", applygate.FreshPGDatabase(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(thebeprofile.NewJMDNProfile().GetMigration()); err != nil {
		t.Fatalf("migration: %v", err)
	}
	const n = 2503 // two full pages and a short one
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	stmt, err := tx.Prepare(`INSERT INTO accounts (address, did_address, balance_wei, nonce, tx_nonce, tx_count_sent, account_type) VALUES ($1,$2,$3,$4,$5,$6,1)`)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < n; i++ {
		a := common.BytesToAddress(crypto.Keccak256([]byte(fmt.Sprintf("leaf-%d", i)))[12:])
		addr := a.Hex() // production write form (EIP-55)
		if i%3 == 0 {
			addr = strings.ToLower(addr) // a lowercase-stored row
		}
		bal := new(big.Int).Mul(big.NewInt(int64(i)), big.NewInt(1e18)).String()
		switch i % 7 {
		case 0:
			bal = "" // FoldAccount normalizes "" to "0"
		case 1:
			bal = "0"
		case 2:
			bal = "999999999999999999999999999999" // VARCHAR(30) max
		}
		if _, err := stmt.Exec(addr, "did:jmdt:test:"+addr, bal, fmt.Sprint(i+1), uint64(i%11)*1_000_003, uint64(i%5)); err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	installReader(t, db)

	contractFold := func(f *consensushash.StateFingerprinterV1) error {
		f.FoldContract(consensushash.ContractLeaf{Address: "0x00000000000000000000000000000000000000c0", Nonce: 3})
		return nil
	}
	for _, fold := range []func(*consensushash.StateFingerprinterV1) error{nil, contractFold} {
		DB_OPs.SetContractFoldHook(fold)
		want, err := fullRowFingerprintV1(fold)
		if err != nil {
			t.Fatal(err)
		}
		got, st, err := DB_OPs.ComputeAccountStateFingerprintV1WithStats(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("leaf scan %s != full-row scan %s (contract fold %v)", got, want, fold != nil)
		}
		if st.Accounts != n || st.Pages != 3 {
			t.Fatalf("stats: %d accounts in %d pages, want %d in 3", st.Accounts, st.Pages, n)
		}
	}
}

// TestFingerprintScale times the production fingerprint function over n
// accounts, through the same ThebeDB reader and DB_OPs listing as block apply,
// next to the full-row scan it replaced, and checks both give the same digest.
func TestFingerprintScale(t *testing.T) {
	n := scaleN(t)
	db := openScaleDB(t, n)
	installReader(t, db)
	DB_OPs.SetContractFoldHook(nil) // accounts only: isolates the SQL scan

	var rows int
	if err := db.QueryRow(`SELECT COUNT(*) FROM accounts`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	perAccount := func(d time.Duration) float64 { return float64(d.Microseconds()) / float64(rows) }
	var leafFP string
	for run := 1; run <= 3; run++ {
		start := time.Now()
		fp, st, err := DB_OPs.ComputeAccountStateFingerprintV1WithStats(context.Background())
		if err != nil {
			t.Fatalf("run %d: %v", run, err)
		}
		d := time.Since(start)
		leafFP = fp
		t.Logf("leaf scan run %d: %d accounts, %d pages, fingerprint %s… in %s (%.2f µs/account; read %s, fold %s)",
			run, st.Accounts, st.Pages, fp[:18], d.Round(time.Millisecond), perAccount(d),
			st.AccountsRead.Round(time.Millisecond), st.AccountsFold.Round(time.Millisecond))
	}
	start := time.Now()
	fullFP, err := fullRowFingerprintV1(nil)
	if err != nil {
		t.Fatal(err)
	}
	d := time.Since(start)
	t.Logf("full-row scan: fingerprint %s… in %s (%.2f µs/account)", fullFP[:18], d.Round(time.Millisecond), perAccount(d))
	if leafFP != fullFP {
		t.Fatalf("leaf scan %s != full-row scan %s", leafFP, fullFP)
	}
}
