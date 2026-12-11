//go:build pgtest

//	JMDN_TEST_PG_DSN="host=127.0.0.1 user=postgres sslmode=disable" \
//	  go test -tags pgtest ./DB_OPs/thebegateway/ -run 'TestGetBlockHash' -v

package thebegateway_test

import (
	"context"
	"fmt"
	"math"
	"sync/atomic"
	"testing"
	"time"

	"github.com/JupiterMetaLabs/ThebeDB/pkg/cache"

	"gossipnode/DB_OPs/thebegateway"
)

// GetBlockHashes returns the hash of each listed height that has a block,
// leaves out heights without one, and reads only the listed rows.
func TestGetBlockHashes(t *testing.T) {
	db := freshDB(t)
	hashOf := func(n int) string { return fmt.Sprintf("0x%064x", n+7) }
	for _, n := range []int{1, 5, 9, 1_000_000} {
		if _, err := db.Exec(`INSERT INTO blocks (block_number, block_hash, parent_hash, timestamp, txs_root, state_root, status)
			VALUES ($1, $2, $2, NOW(), $2, $2, 1)`, n, hashOf(n)); err != nil {
			t.Fatal(err)
		}
	}
	r := thebegateway.NewThebeReader(db, nil, nil)
	got, err := r.GetBlockHashes(context.Background(), []uint64{1, 2, 9, 1_000_000})
	if err != nil {
		t.Fatal(err)
	}
	want := map[uint64]string{1: hashOf(1), 9: hashOf(9), 1_000_000: hashOf(1_000_000)}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for n, h := range want {
		if got[n] != h {
			t.Fatalf("height %d: got %q, want %q", n, got[n], h)
		}
	}
	if empty, err := r.GetBlockHashes(context.Background(), nil); err != nil || len(empty) != 0 {
		t.Fatalf("no heights: got %v, %v", empty, err)
	}
}

// countingCache fails nothing and counts every cache access, so a test can
// show a read path never touches the cache.
type countingCache struct{ calls atomic.Int64 }

func (c *countingCache) Get(context.Context, string) ([]byte, error) {
	c.calls.Add(1)
	return nil, cache.ErrMiss
}
func (c *countingCache) Set(context.Context, string, []byte, time.Duration) error {
	c.calls.Add(1)
	return nil
}
func (c *countingCache) Delete(context.Context, ...string) error {
	c.calls.Add(1)
	return nil
}
func (c *countingCache) Exists(context.Context, string) (bool, error) {
	c.calls.Add(1)
	return false, nil
}
func (c *countingCache) Keys(context.Context, string, int64) ([]string, error) {
	c.calls.Add(1)
	return nil, nil
}
func (c *countingCache) TTL(context.Context, string) (time.Duration, error) {
	c.calls.Add(1)
	return 0, nil
}
func (c *countingCache) Close() error { return nil }

// GetBlockHashRange lists (height, hash) of the blocks in [from, to] in
// ascending order, leaves out heights without a block, never touches the
// cache, and copes with bounds outside BIGINT.
func TestGetBlockHashRange(t *testing.T) {
	db := freshDB(t)
	hashOf := func(n int64) string { return fmt.Sprintf("0x%064x", n+7) }
	// Inserted out of order: the result order must come from the query.
	stored := []int64{9, 1, 5, 10, 64, math.MaxInt64}
	for _, n := range stored {
		if _, err := db.Exec(`INSERT INTO blocks (block_number, block_hash, parent_hash, timestamp, txs_root, state_root, status)
			VALUES ($1, $2, $2, NOW(), $2, $2, 1)`, n, hashOf(n)); err != nil {
			t.Fatal(err)
		}
	}
	cc := &countingCache{}
	r := thebegateway.NewThebeReader(db, nil, cc)
	ctx := context.Background()

	check := func(from, to uint64, want ...int64) {
		t.Helper()
		got, err := r.GetBlockHashRange(ctx, from, to)
		if err != nil {
			t.Fatalf("[%d,%d]: %v", from, to, err)
		}
		if got == nil {
			t.Fatalf("[%d,%d]: nil slice, want non-nil", from, to)
		}
		if len(got) != len(want) {
			t.Fatalf("[%d,%d]: got %v, want heights %v", from, to, got, want)
		}
		for i, n := range want {
			if got[i].BlockNumber != uint64(n) || got[i].BlockHash != hashOf(n) {
				t.Fatalf("[%d,%d] #%d: got %+v, want {%d %s}", from, to, i, got[i], n, hashOf(n))
			}
		}
	}
	check(0, 10, 1, 5, 9, 10) // inclusive both ends, gaps omitted
	check(1, 1, 1)            // single height
	check(5, 9, 5, 9)
	check(2, 4)                                           // no blocks in range: empty, not nil
	check(1, 64, 1, 5, 9, 10, 64)                         // 64-height window
	check(11, 63)                                         // above the tip of the low cluster
	check(10, 1)                                          // from > to: empty, no error
	check(math.MaxInt64-3, math.MaxUint64, math.MaxInt64) // to clamped to BIGINT max
	check(math.MaxInt64+1, math.MaxUint64)                // unstorable heights: empty

	if n := cc.calls.Load(); n != 0 {
		t.Fatalf("GetBlockHashRange touched the cache %d times; it must pass through", n)
	}
}
