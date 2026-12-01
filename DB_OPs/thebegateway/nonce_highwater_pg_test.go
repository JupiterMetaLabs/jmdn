//go:build pgtest

//	JMDN_TEST_PG_DSN="host=127.0.0.1 user=postgres sslmode=disable" \
//	  go test -tags pgtest ./DB_OPs/thebegateway/ -run TestGetSentTxNonceHighWater -v

package thebegateway_test

import (
	"context"
	"fmt"
	"math"
	"strings"
	"testing"

	"gossipnode/DB_OPs/thebegateway"
)

// GetSentTxNonceHighWater returns, over the sender's outgoing txs at or below
// a height, the newest block and the highest nonce (not the newest row's, see
// the mixed sender); ignores txs it only received; reads a nonce above BIGINT
// without a cast failure; and is an index-only scan on the sender's nonce index.
func TestGetSentTxNonceHighWater(t *testing.T) {
	db := freshDB(t)
	const (
		sender = "0x5555555555555555555555555555555555555555"
		mixed  = "0x451e9eF6bfe7d2F9ea045f9F6c21222768989E0E"
		other  = "0x6666666666666666666666666666666666666666"
	)
	h := func(n int) string { return fmt.Sprintf("0x%064x", n) }
	for _, n := range []int{5, 9, 15} {
		if _, err := db.Exec(`INSERT INTO blocks (block_number, block_hash, parent_hash, timestamp, txs_root, state_root, status)
			VALUES ($1, $2, $2, NOW(), $2, $2, 1)`, n, h(n)); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO snapshots (block_number, block_hash) VALUES ($1, $2)`, n, h(n)); err != nil {
			t.Fatal(err)
		}
	}
	tx := func(i, block, idx int, from, to, nonce string) {
		t.Helper()
		if _, err := db.Exec(`INSERT INTO transactions (tx_hash, block_number, tx_index, from_addr, to_addr, nonce, sig_v, sig_r, sig_s)
			VALUES ($1, $2, $3, $4, $5, $6::numeric, 27, $1, $1)`, h(1000+i), block, idx, from, to, nonce); err != nil {
			t.Fatal(err)
		}
	}
	tx(1, 5, 0, sender, other, "0")
	tx(2, 9, 0, sender, other, "1")
	tx(3, 9, 1, sender, other, "2")                     // later in the same block
	tx(4, 15, 0, other, sender, "40")                   // received, not sent
	tx(5, 15, 1, sender, other, "18446744073709551615") // max uint64, above BIGINT
	// Mainnet shape: a higher nonce first, then the same nonce again, then a
	// lower one. The high-water mark is the maximum, not the newest row.
	tx(6, 5, 1, mixed, other, "897")
	tx(7, 9, 2, mixed, other, "897")
	tx(8, 15, 2, mixed, other, "122")

	r := thebegateway.NewThebeReader(db, nil, nil)
	ctx := context.Background()
	for _, c := range []struct {
		at                   uint64
		wantBlock, wantNonce uint64
		wantFound            bool
	}{
		{4, 0, 0, false},
		{5, 5, 0, true},
		{8, 5, 0, true},
		{9, 9, 2, true},
		{14, 9, 2, true},
		{15, 15, 18446744073709551615, true},
		{99, 15, 18446744073709551615, true},
	} {
		b, n, found, err := r.GetSentTxNonceHighWater(ctx, sender, c.at)
		if err != nil || b != c.wantBlock || n != c.wantNonce || found != c.wantFound {
			t.Errorf("at %d: got (%d, %d, %v, %v), want (%d, %d, %v)", c.at, b, n, found, err, c.wantBlock, c.wantNonce, c.wantFound)
		}
	}
	// The "any height" bound GetTxNonceAtBlock uses (BIGINT max) is accepted.
	if b, _, found, err := r.GetSentTxNonceHighWater(ctx, sender, math.MaxInt64); err != nil || !found || b != 15 {
		t.Fatalf("at MaxInt64: got block %d found=%v err=%v, want 15", b, found, err)
	}
	for _, c := range []struct{ at, wantBlock, wantNonce uint64 }{{5, 5, 897}, {9, 9, 897}, {15, 15, 897}} {
		b, n, found, err := r.GetSentTxNonceHighWater(ctx, mixed, c.at)
		if err != nil || !found || b != c.wantBlock || n != c.wantNonce {
			t.Errorf("mixed at %d: got (%d, %d, %v, %v), want (%d, %d)", c.at, b, n, found, err, c.wantBlock, c.wantNonce)
		}
	}
	if _, _, found, err := r.GetSentTxNonceHighWater(ctx, "0x7777777777777777777777777777777777777777", 99); err != nil || found {
		t.Fatalf("no txs: found=%v err=%v", found, err)
	}

	// Plan check: the probe is an index-only scan on idx_txn_from_block_nonce,
	// so a sender with many rows is served from the index, never the table.
	// VACUUM sets the visibility map an index-only scan relies on (autovacuum
	// does that in production). One connection, so the SET applies to the
	// EXPLAIN.
	if _, err := db.ExecContext(ctx, `VACUUM ANALYZE transactions`); err != nil {
		t.Fatal(err)
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `SET enable_seqscan = off`); err != nil {
		t.Fatal(err)
	}
	rows, err := conn.QueryContext(ctx, `EXPLAIN SELECT max(block_number), max(nonce)::text FROM transactions
		WHERE from_addr = $1 AND block_number <= $2`, sender, 99)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan strings.Builder
	for rows.Next() {
		var line string
		_ = rows.Scan(&line)
		plan.WriteString(line + "\n")
	}
	if !strings.Contains(plan.String(), "Index Only Scan using idx_txn_from_block_nonce") {
		t.Fatalf("expected an index-only scan on idx_txn_from_block_nonce:\n%s", plan.String())
	}
}
