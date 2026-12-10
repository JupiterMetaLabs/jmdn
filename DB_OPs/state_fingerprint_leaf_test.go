package DB_OPs

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"runtime"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"gossipnode/DB_OPs/store"
	"gossipnode/DB_OPs/thebegateway"
	"gossipnode/consensushash"
)

// leafAddress must equal what the full-row fingerprint scan hashed for the
// same stored string: strings.ToLower(common.HexToAddress(raw).Hex()). It is
// checked for random addresses in every stored case form and for malformed
// strings, where HexToAddress pads, truncates or zeroes.
func TestLeafAddressMatchesFullRowForm(t *testing.T) {
	want := func(raw string) string { return strings.ToLower(common.HexToAddress(raw).Hex()) }
	cases := []string{
		"", "0x", "0x0", "0X00000000000000000000000000000000000000A1",
		"0x00000000000000000000000000000000000000b2",
		"00000000000000000000000000000000000000c3", // no prefix
		"0xABCDEF", // short: left-padded
		"0x0123456789abcdef0123456789abcdef0123456789", // long: keeps the last 20 bytes
		"0x00000000000000000000000000000000000000a1  ", // CHAR(42)-style trailing spaces
		"0xzz000000000000000000000000000000000000a1",   // not hex
	}
	for i := 0; i < 2000; i++ {
		var b [20]byte
		if _, err := rand.Read(b[:]); err != nil {
			t.Fatal(err)
		}
		a := common.BytesToAddress(b[:])
		cases = append(cases, a.Hex(), strings.ToLower(a.Hex()), "0x"+strings.ToUpper(hex.EncodeToString(b[:])))
	}
	for _, raw := range cases {
		if got, exp := leafAddress(raw), want(raw); got != exp {
			t.Fatalf("leafAddress(%q) = %q, full-row form %q", raw, got, exp)
		}
	}
}

// leafHandle serves ListAccountLeavesAfter from a sorted in-memory table with
// the SQL keyset semantics (rows whose lowercased address is strictly greater
// than the lowercased cursor, ascending, at most limit).
type leafHandle struct {
	store.ThebeHandle
	rows    []thebegateway.AccountLeafRecord // sorted by lowercased address
	failAt  int                              // call number that fails (0 = never)
	panicAt int                              // call number that panics (0 = never)
	calls   atomic.Int32
}

func (h *leafHandle) ListAccountLeavesAfter(_ context.Context, after string, limit int) ([]thebegateway.AccountLeafRecord, error) {
	n := int(h.calls.Add(1))
	if h.failAt != 0 && n == h.failAt {
		return nil, errors.New("injected read failure")
	}
	if h.panicAt != 0 && n == h.panicAt {
		panic("injected read panic")
	}
	cur := strings.ToLower(after)
	i := sort.Search(len(h.rows), func(i int) bool { return strings.ToLower(h.rows[i].Address) > cur })
	end := i + limit
	if end > len(h.rows) {
		end = len(h.rows)
	}
	return append([]thebegateway.AccountLeafRecord(nil), h.rows[i:end]...), nil
}

func leafTable(n int) ([]thebegateway.AccountLeafRecord, []consensushash.AccountLeaf) {
	rows := make([]thebegateway.AccountLeafRecord, n)
	leaves := make([]consensushash.AccountLeaf, n)
	for i := range rows {
		a := common.BytesToAddress(crypto.Keccak256([]byte(fmt.Sprintf("acct-%d", i)))[12:])
		bal := fmt.Sprint(i * 1000)
		if i%7 == 0 {
			bal = ""
		}
		rows[i] = thebegateway.AccountLeafRecord{Address: a.Hex(), BalanceWei: bal, TxNonce: uint64(i % 9), TxCountSent: uint64(i % 4)}
		leaves[i] = consensushash.AccountLeaf{Address: a.Hex(), Balance: bal, TxNonce: uint64(i % 9), TxCountSent: uint64(i % 4)}
	}
	sort.Slice(rows, func(i, j int) bool { return strings.ToLower(rows[i].Address) < strings.ToLower(rows[j].Address) })
	return rows, leaves
}

// The streamed, overlapped leaf scan folds every account exactly once in
// canonical order: its digest equals consensushash.StateFingerprintV1 over the
// same leaves, for a short last page and for an exact multiple of the page size.
func TestFingerprintLeafScanEqualsCanonicalDigest(t *testing.T) {
	for _, n := range []int{0, 1, 999, 1000, 2000, 2503} {
		rows, leaves := leafTable(n)
		SetGlobalHandle(&leafHandle{rows: rows})
		SetContractFoldHook(nil)
		got, st, err := ComputeAccountStateFingerprintV1WithStats(context.Background())
		SetGlobalHandle(nil)
		if err != nil {
			t.Fatalf("n=%d: %v", n, err)
		}
		if want := consensushash.StateFingerprintV1(leaves, nil).Hex(); got != want {
			t.Fatalf("n=%d: fingerprint %s, canonical %s", n, got, want)
		}
		if wantPages := n/leafPageSize + 1; st.Accounts != n || st.Pages != wantPages {
			t.Fatalf("n=%d: %d accounts in %d pages, want %d in %d", n, st.Accounts, st.Pages, n, wantPages)
		}
	}
}

// A failed page read fails the fingerprint, and the reader goroutine has exited
// by the time the call returns.
func TestFingerprintLeafScanReadErrorFails(t *testing.T) {
	rows, _ := leafTable(3500)
	h := &leafHandle{rows: rows, failAt: 3}
	SetGlobalHandle(h)
	defer SetGlobalHandle(nil)
	before := runtime.NumGoroutine()
	_, _, err := ComputeAccountStateFingerprintV1WithStats(context.Background())
	if err == nil || !strings.Contains(err.Error(), "injected read failure") {
		t.Fatalf("err = %v, want the injected read failure", err)
	}
	if got := h.calls.Load(); got != 3 {
		t.Fatalf("%d page reads, want 3 (no read after the failure)", got)
	}
	if after := runtime.NumGoroutine(); after > before {
		t.Fatalf("goroutines %d -> %d: reader leaked", before, after)
	}
}

// A panic in the database layer on the reader goroutine fails the fingerprint
// with an error instead of crashing the process, and leaves no reader behind.
func TestFingerprintLeafScanReadPanicFails(t *testing.T) {
	rows, _ := leafTable(3500)
	h := &leafHandle{rows: rows, panicAt: 2}
	SetGlobalHandle(h)
	defer SetGlobalHandle(nil)
	before := runtime.NumGoroutine()
	_, _, err := ComputeAccountStateFingerprintV1WithStats(context.Background())
	if err == nil || !strings.Contains(err.Error(), "injected read panic") {
		t.Fatalf("err = %v, want the recovered read panic", err)
	}
	if got := h.calls.Load(); got != 2 {
		t.Fatalf("%d page reads, want 2 (no read after the panic)", got)
	}
	if after := runtime.NumGoroutine(); after > before {
		t.Fatalf("goroutines %d -> %d: reader leaked", before, after)
	}
}

// A cancelled context fails the fingerprint with the context's error.
func TestFingerprintLeafScanHonoursContext(t *testing.T) {
	rows, _ := leafTable(10)
	SetGlobalHandle(&leafHandle{rows: rows})
	defer SetGlobalHandle(nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := ComputeAccountStateFingerprintV1WithStats(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

// stop ends a listing the caller abandons, even with the reader parked on a
// full channel, and returns only once the reader has exited.
func TestStreamAccountLeafPagesStopEndsReader(t *testing.T) {
	rows, _ := leafTable(5000)
	h := &leafHandle{rows: rows}
	SetGlobalHandle(h)
	defer SetGlobalHandle(nil)
	pages, stop := streamAccountLeafPages(context.Background())
	if p := <-pages; p.err != nil || len(p.leaves) != leafPageSize {
		t.Fatalf("first page: %d leaves, err %v", len(p.leaves), p.err)
	}
	stopped := make(chan struct{})
	go func() { stop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("stop did not return")
	}
	if got := h.calls.Load(); got > 3 {
		t.Fatalf("%d page reads after one consumed page; the reader kept going", got)
	}
}
