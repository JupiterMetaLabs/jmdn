package DB_OPs

// GetBlockHashRange backs jmdt_getBlockHashes, which fleet status calls on
// every node for its last K heights. It must cost one two-column range read:
// none of the per-block reads GetZKBlockByNumber makes (blocks row, multi-MB
// ZK proof, transactions, L1 finality).

import (
	"context"
	"errors"
	"testing"
	"time"

	"gossipnode/DB_OPs/store"
	"gossipnode/DB_OPs/thebegateway"
	"gossipnode/config"
)

// hashRangeHandle answers GetBlockHashRange from rows and records every call.
// Any other ThebeHandle method panics (nil embedded interface) except the
// heavy per-block reads, which are counted so a test can say they were not
// made.
type hashRangeHandle struct {
	store.ThebeHandle
	rows             []thebegateway.BlockHashRef
	err              error
	rangeCalls       int
	from, to         uint64
	deadline         time.Duration
	heavy            map[string]int
	block            *thebegateway.BlockRecord
	blockHashesCalls int
}

func (h *hashRangeHandle) GetBlockHashRange(ctx context.Context, from, to uint64) ([]thebegateway.BlockHashRef, error) {
	h.rangeCalls++
	h.from, h.to = from, to
	if d, ok := ctx.Deadline(); ok {
		h.deadline = time.Until(d)
	}
	if h.err != nil {
		return nil, h.err
	}
	var out []thebegateway.BlockHashRef
	for _, r := range h.rows {
		if r.BlockNumber >= from && r.BlockNumber <= to {
			out = append(out, r)
		}
	}
	return out, nil
}

func (h *hashRangeHandle) note(m string) {
	if h.heavy == nil {
		h.heavy = map[string]int{}
	}
	h.heavy[m]++
}

func (h *hashRangeHandle) GetBlock(_ context.Context, n uint64) (*thebegateway.BlockRecord, error) {
	h.note("GetBlock")
	if h.block != nil && h.block.BlockNumber == n {
		return h.block, nil
	}
	return nil, errors.New("not found")
}

func (h *hashRangeHandle) GetZKProof(context.Context, uint64) (*thebegateway.ZKProofRecord, error) {
	h.note("GetZKProof")
	return nil, errors.New("no rows in result set")
}

func (h *hashRangeHandle) GetTransactionsByBlock(context.Context, uint64) ([]*thebegateway.TransactionRecord, error) {
	h.note("GetTransactionsByBlock")
	return nil, nil
}

func (h *hashRangeHandle) GetL1FinalityForBlock(context.Context, uint64) (*thebegateway.L1FinalityRecord, error) {
	h.note("GetL1FinalityForBlock")
	return nil, nil
}

func (h *hashRangeHandle) GetBlockHashes(context.Context, []uint64) (map[uint64]string, error) {
	h.blockHashesCalls++
	return nil, nil
}

func (h *hashRangeHandle) BulkGetBlocks(context.Context, uint64, uint64) ([]*thebegateway.BlockRecord, error) {
	h.note("BulkGetBlocks")
	return nil, nil
}

const (
	storedHashA = "0x00000000000000000000000000000000000000000000000000000000000000a5"
	// Stored in a form common.HexToHash still reads (upper case): the read
	// must normalise it exactly as the full-block read does.
	storedHashB = "0xABCDEF0000000000000000000000000000000000000000000000000000001234"
)

func TestGetBlockHashRange_OneRangeReadNothingElse(t *testing.T) {
	h := &hashRangeHandle{rows: []thebegateway.BlockHashRef{
		{BlockNumber: 3, BlockHash: storedHashA},
		{BlockNumber: 7, BlockHash: storedHashB},
	}}
	got, err := GetBlockHashRange(context.Background(), &config.PooledConnection{Handle: h}, 2, 9)
	if err != nil {
		t.Fatal(err)
	}
	if h.rangeCalls != 1 || h.from != 2 || h.to != 9 {
		t.Fatalf("range reads = %d (%d..%d), want exactly one of 2..9", h.rangeCalls, h.from, h.to)
	}
	if len(h.heavy) != 0 || h.blockHashesCalls != 0 {
		t.Fatalf("made other reads %v (GetBlockHashes x%d); want only the range read", h.heavy, h.blockHashesCalls)
	}
	if h.deadline <= 0 || h.deadline > 5*time.Second {
		t.Fatalf("read deadline %v, want the 5s per-read deadline", h.deadline)
	}
	if len(got) != 2 || got[0].Number != 3 || got[1].Number != 7 {
		t.Fatalf("got %+v, want heights 3 and 7 in order", got)
	}
	if got[1].Hash.Hex() != "0xabcdef0000000000000000000000000000000000000000000000000000001234" {
		t.Fatalf("hash not normalised: %s", got[1].Hash.Hex())
	}
}

// The hash returned is the one GetZKBlockByNumber (eth_getBlockByNumber's
// read) yields for the same stored row.
func TestGetBlockHashRange_SameHashAsFullBlockRead(t *testing.T) {
	for _, stored := range []string{storedHashA, storedHashB} {
		h := &hashRangeHandle{
			rows:  []thebegateway.BlockHashRef{{BlockNumber: 7, BlockHash: stored}},
			block: &thebegateway.BlockRecord{BlockNumber: 7, BlockHash: stored, ParentHash: storedHashA, StateRoot: storedHashA, TxsRoot: storedHashA, Timestamp: time.Unix(1_780_000_000, 0)},
		}
		conn := &config.PooledConnection{Handle: h}
		full, err := GetZKBlockByNumber(conn, 7)
		if err != nil {
			t.Fatal(err)
		}
		got, err := GetBlockHashRange(context.Background(), conn, 7, 7)
		if err != nil || len(got) != 1 {
			t.Fatalf("got %+v, %v", got, err)
		}
		if got[0].Hash != full.BlockHash {
			t.Fatalf("stored %s: range read %s, full block read %s", stored, got[0].Hash.Hex(), full.BlockHash.Hex())
		}
	}
}

func TestGetBlockHashRange_RefusesBadRanges(t *testing.T) {
	h := &hashRangeHandle{}
	conn := &config.PooledConnection{Handle: h}
	for _, c := range []struct{ from, to uint64 }{
		{5, 4},          // from > to
		{0, 64},         // 65 heights
		{0, ^uint64(0)}, // to-from+1 overflows
		{100, 100 + 64}, // 65 heights
		{^uint64(0) - 64, ^uint64(0)},
	} {
		if _, err := GetBlockHashRange(context.Background(), conn, c.from, c.to); err == nil {
			t.Errorf("%d..%d: want an error", c.from, c.to)
		}
	}
	if h.rangeCalls != 0 {
		t.Fatalf("a refused range reached the store %d times", h.rangeCalls)
	}
	if _, err := GetBlockHashRange(context.Background(), conn, 100, 163); err != nil {
		t.Fatalf("64 heights must be accepted: %v", err)
	}
}

func TestGetBlockHashRange_StoreErrorIsReturned(t *testing.T) {
	h := &hashRangeHandle{err: errors.New("pg down")}
	if _, err := GetBlockHashRange(context.Background(), &config.PooledConnection{Handle: h}, 1, 2); err == nil {
		t.Fatal("want the store error")
	}
}
