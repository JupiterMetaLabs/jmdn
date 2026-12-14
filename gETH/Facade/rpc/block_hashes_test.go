package rpc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"gossipnode/DB_OPs"
	"gossipnode/DB_OPs/store"
	"gossipnode/DB_OPs/thebegateway"
	"gossipnode/gETH/Facade/Service"
	"gossipnode/gETH/Facade/Service/Types"
)

// hashesService answers BlockHashes from a fixed chain; any other call panics
// (nil embedded interface), so the handler is shown to make no other call.
type hashesService struct {
	Service.Service
	blocks   map[uint64][]byte
	err      error
	calls    int
	from, to uint64
}

func (s *hashesService) BlockHashes(_ context.Context, from, to uint64) ([]Types.BlockHashEntry, error) {
	s.calls++
	s.from, s.to = from, to
	if s.err != nil {
		return nil, s.err
	}
	var out []Types.BlockHashEntry
	for n := from; n <= to && n >= from; n++ {
		if h, ok := s.blocks[n]; ok {
			out = append(out, Types.BlockHashEntry{Number: n, Hash: h})
		}
		if n == ^uint64(0) {
			break
		}
	}
	return out, nil
}

func hashBytes(n uint64) []byte {
	b := make([]byte, 32)
	b[0] = 0xAB
	b[31] = byte(n)
	b[30] = byte(n >> 8)
	return b
}

func newHashesService(heights ...uint64) *hashesService {
	s := &hashesService{blocks: map[uint64][]byte{}}
	for _, n := range heights {
		s.blocks[n] = hashBytes(n)
	}
	return s
}

func callBlockHashes(t *testing.T, svc Service.Service, params ...any) (Response, []blockHashJSON) {
	t.Helper()
	resp, _ := NewHandlers(svc).Handle(context.Background(), Request{Jsonrpc: "2.0", Method: "jmdt_getBlockHashes", Params: params, ID: 1})
	if resp.Error != nil {
		return resp, nil
	}
	if resp.Result == nil {
		t.Fatalf("no result and no error: %+v", resp)
	}
	var got []blockHashJSON
	if err := json.Unmarshal(*resp.Result, &got); err != nil {
		t.Fatalf("result %s: %v", string(*resp.Result), err)
	}
	return resp, got
}

func TestGetBlockHashes_OrderedAndOmitsMissing(t *testing.T) {
	svc := newHashesService(9, 10, 12, 13, 300) // 11 missing (pruned), 14+ above the tip
	resp, got := callBlockHashes(t, svc, "0x9", "0xf")
	if resp.Error != nil {
		t.Fatalf("unexpected error %+v", resp.Error)
	}
	want := []uint64{9, 10, 12, 13}
	if len(got) != len(want) {
		t.Fatalf("got %+v, want heights %v", got, want)
	}
	for i, n := range want {
		wantNum := fmt.Sprintf("0x%x", n)
		wantHash := fmt.Sprintf("0xab%058x%04x", 0, n)
		if got[i].Number != wantNum || got[i].Hash != wantHash {
			t.Fatalf("#%d: got %+v, want {%s %s}", i, got[i], wantNum, wantHash)
		}
	}
	if svc.calls != 1 || svc.from != 9 || svc.to != 15 {
		t.Fatalf("service called %d times with %d..%d, want once with 9..15", svc.calls, svc.from, svc.to)
	}
}

// Exact wire form: keys "number" and "hash", lower-case hex, no padding on
// the number, 64 hex digits in the hash.
func TestGetBlockHashes_WireFormat(t *testing.T) {
	svc := newHashesService(31)
	resp, _ := callBlockHashes(t, svc, "0x1f", "0x1f")
	want := `[{"number":"0x1f","hash":"0xab0000000000000000000000000000000000000000000000000000000000001f"}]`
	if string(*resp.Result) != want {
		t.Fatalf("result %s\nwant   %s", string(*resp.Result), want)
	}
}

func TestGetBlockHashes_EmptyIsArray(t *testing.T) {
	svc := newHashesService(1)
	resp, got := callBlockHashes(t, svc, "0x100", "0x13f")
	if resp.Error != nil || len(got) != 0 || string(*resp.Result) != "[]" {
		t.Fatalf("want result [], got %+v / %s", resp.Error, func() string {
			if resp.Result == nil {
				return "<nil>"
			}
			return string(*resp.Result)
		}())
	}
}

// Hex quantity, JSON number and decimal string all name the same heights.
func TestGetBlockHashes_ParamForms(t *testing.T) {
	forms := [][2]any{
		{"0x5", "0x8"},
		{float64(5), float64(8)},
		{"5", "8"},
		{"0x5", float64(8)},
		{"5", "0x8"},
	}
	for _, f := range forms {
		svc := newHashesService(5, 6, 7, 8)
		resp, got := callBlockHashes(t, svc, f[0], f[1])
		if resp.Error != nil || len(got) != 4 || svc.from != 5 || svc.to != 8 {
			t.Fatalf("params %#v: got %+v (err %+v), service asked %d..%d", f, got, resp.Error, svc.from, svc.to)
		}
	}
	// The largest storable height is accepted as a decimal string.
	svc0 := newHashesService()
	if resp, _ := callBlockHashes(t, svc0, "9223372036854775807", "9223372036854775807"); resp.Error != nil || svc0.from != math.MaxInt64 || svc0.to != math.MaxInt64 {
		t.Fatalf("decimal MaxInt64: err %+v, service asked %d..%d", resp.Error, svc0.from, svc0.to)
	}
	// Single height, and the full 64-height window.
	svc := newHashesService(0)
	if resp, got := callBlockHashes(t, svc, "0x0", float64(0)); resp.Error != nil || len(got) != 1 {
		t.Fatalf("0..0: %+v %+v", got, resp.Error)
	}
	svc = newHashesService()
	if resp, _ := callBlockHashes(t, svc, "1000", "1063"); resp.Error != nil || svc.to-svc.from+1 != 64 {
		t.Fatalf("64 heights must be accepted: %+v", resp.Error)
	}
}

func TestGetBlockHashes_InvalidParams(t *testing.T) {
	cases := []struct {
		name   string
		params []any
	}{
		{"no params", nil},
		{"one param", []any{"0x1"}},
		{"tag from", []any{"latest", "0x5"}},
		{"tag to", []any{"0x1", "latest"}},
		{"empty string", []any{"", "0x5"}},
		{"bad hex", []any{"0xzz", "0x5"}},
		{"negative hex", []any{"0x-1", "0x5"}},
		{"hex above uint64", []any{"0x1", "0x10000000000000000"}},
		{"negative number", []any{float64(-1), float64(5)}},
		{"fractional number", []any{float64(1.5), float64(5)}},
		{"signed decimal", []any{"+1", "5"}},
		{"decimal with space", []any{" 1", "5"}},
		{"decimal above uint64", []any{"1", "18446744073709551616"}},
		{"decimal above int64", []any{"9223372036854775808", "9223372036854775808"}},
		{"decimal range crossing int64", []any{"9223372036854775800", "9223372036854775808"}},
		{"bool", []any{true, "0x5"}},
		{"null", []any{nil, "0x5"}},
		{"object", []any{map[string]any{"blockNumber": "0x1"}, "0x5"}},
		{"from above to", []any{"0x9", "0x8"}},
		{"65 heights", []any{"0x0", "0x40"}},
		{"65 heights decimal", []any{"100", "164"}},
		{"whole uint64 range", []any{"0x0", "0xffffffffffffffff"}},
	}
	for _, c := range cases {
		svc := newHashesService(1, 2, 3)
		resp, _ := callBlockHashes(t, svc, c.params...)
		if resp.Error == nil || resp.Error.Code != -32602 {
			t.Errorf("%s: want -32602, got %+v", c.name, resp)
		}
		if svc.calls != 0 {
			t.Errorf("%s: invalid params reached the service", c.name)
		}
	}
}

// A backend failure is a server error (-32000), not invalid params and not
// an empty list that would read as "no blocks".
func TestGetBlockHashes_BackendError(t *testing.T) {
	svc := &hashesService{err: errors.New("pg down")}
	resp, _ := callBlockHashes(t, svc, "0x1", "0x2")
	if resp.Error == nil || resp.Error.Code != -32000 || resp.Result != nil {
		t.Fatalf("want a -32000 error and no result, got %+v", resp)
	}
}

// The method writes the one access line per call and nothing else at INFO
// from the handler; the access line carries its name.
func TestGetBlockHashes_AccessLine(t *testing.T) {
	var mu sync.Mutex
	var methods []string
	prev := accessLog
	accessLog = func(_ context.Context, method string, _ Response, _ time.Duration) {
		mu.Lock()
		methods = append(methods, method)
		mu.Unlock()
	}
	t.Cleanup(func() { accessLog = prev })
	callBlockHashes(t, newHashesService(1), "0x1", "0x1")
	if len(methods) != 1 || methods[0] != "jmdt_getBlockHashes" {
		t.Fatalf("access lines %v, want one for jmdt_getBlockHashes", methods)
	}
}

// fakeChainHandle is a ThebeHandle holding one block, answering both the full
// read eth_getBlockByNumber makes and the range read jmdt_getBlockHashes
// makes, counting the reads each one does.
type fakeChainHandle struct {
	store.ThebeHandle
	mu    sync.Mutex
	rec   *thebegateway.BlockRecord
	reads map[string]int
}

func (h *fakeChainHandle) count(m string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.reads[m]++
}

func (h *fakeChainHandle) GetBlock(_ context.Context, n uint64) (*thebegateway.BlockRecord, error) {
	h.count("GetBlock")
	if n != h.rec.BlockNumber {
		return nil, errors.New("not found")
	}
	return h.rec, nil
}

func (h *fakeChainHandle) GetZKProof(context.Context, uint64) (*thebegateway.ZKProofRecord, error) {
	h.count("GetZKProof")
	return nil, errors.New("no rows in result set")
}

func (h *fakeChainHandle) GetTransactionsByBlock(context.Context, uint64) ([]*thebegateway.TransactionRecord, error) {
	h.count("GetTransactionsByBlock")
	return nil, nil
}

func (h *fakeChainHandle) GetL1FinalityForBlock(context.Context, uint64) (*thebegateway.L1FinalityRecord, error) {
	h.count("GetL1FinalityForBlock")
	return nil, nil
}

func (h *fakeChainHandle) GetBlockHashRange(_ context.Context, from, to uint64) ([]thebegateway.BlockHashRef, error) {
	h.count("GetBlockHashRange")
	if h.rec.BlockNumber < from || h.rec.BlockNumber > to {
		return []thebegateway.BlockHashRef{}, nil
	}
	return []thebegateway.BlockHashRef{{BlockNumber: h.rec.BlockNumber, BlockHash: h.rec.BlockHash}}, nil
}

func (h *fakeChainHandle) snapshot() map[string]int {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make(map[string]int, len(h.reads))
	for k, v := range h.reads {
		out[k] = v
	}
	h.reads = map[string]int{}
	return out
}

// Through the real Service and DB_OPs, over the same stored block:
// jmdt_getBlockHashes' "hash" equals eth_getBlockByNumber's "hash", and the
// new method reads one range and none of the transactions or L1 finality that
// eth_getBlockByNumber reads (neither reads the proof).
func TestGetBlockHashes_SameHashAsGetBlockByNumber(t *testing.T) {
	for _, stored := range []string{
		"0x5e1f00000000000000000000000000000000000000000000000000000000c0de",
		"0x5E1F00000000000000000000000000000000000000000000000000000000C0DE", // upper-case text: both must normalise alike
	} {
		zero := "0x" + strings.Repeat("0", 64)
		h := &fakeChainHandle{reads: map[string]int{}, rec: &thebegateway.BlockRecord{
			BlockNumber: 0x2a, BlockHash: stored, ParentHash: zero, StateRoot: zero, TxsRoot: zero,
			Timestamp: time.Unix(1_780_000_000, 0),
			ZKVMAddr:  "0x00000000000000000000000000000000000000a1", CoinbaseAddr: "0x00000000000000000000000000000000000000a1",
		}}
		DB_OPs.SetGlobalHandle(h)
		t.Cleanup(func() { DB_OPs.SetGlobalHandle(nil) })
		svc := &Service.ServiceImpl{ChainIDValue: 1}
		hd := NewHandlers(svc)

		full, _ := hd.Handle(context.Background(), Request{Jsonrpc: "2.0", Method: "eth_getBlockByNumber", Params: []any{"0x2a", false}, ID: 1})
		if full.Error != nil || full.Result == nil {
			t.Fatalf("eth_getBlockByNumber: %+v", full.Error)
		}
		var blk map[string]any
		if err := json.Unmarshal(*full.Result, &blk); err != nil {
			t.Fatal(err)
		}
		fullReads := h.snapshot()
		if fullReads["GetBlock"] == 0 || fullReads["GetTransactionsByBlock"] == 0 {
			t.Fatalf("fake does not see eth_getBlockByNumber's reads (%v); the comparison below would prove nothing", fullReads)
		}
		if fullReads["GetZKProof"] != 0 {
			t.Fatalf("eth_getBlockByNumber read the ZK proof (%v)", fullReads)
		}

		resp, _ := hd.Handle(context.Background(), Request{Jsonrpc: "2.0", Method: "jmdt_getBlockHashes", Params: []any{"0x20", "0x2f"}, ID: 2})
		if resp.Error != nil || resp.Result == nil {
			t.Fatalf("jmdt_getBlockHashes: %+v", resp.Error)
		}
		var got []blockHashJSON
		if err := json.Unmarshal(*resp.Result, &got); err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || got[0].Hash != blk["hash"] || got[0].Number != blk["number"] {
			t.Fatalf("stored %s: jmdt_getBlockHashes %+v, eth_getBlockByNumber number=%v hash=%v", stored, got, blk["number"], blk["hash"])
		}
		reads := h.snapshot()
		if len(reads) != 1 || reads["GetBlockHashRange"] != 1 {
			t.Fatalf("jmdt_getBlockHashes made reads %v; want exactly one GetBlockHashRange and no GetBlock/GetZKProof/GetTransactionsByBlock/GetL1FinalityForBlock", reads)
		}
	}
}
