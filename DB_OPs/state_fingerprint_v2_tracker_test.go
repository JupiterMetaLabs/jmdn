package DB_OPs

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"sort"
	"strings"
	"sync"
	"testing"

	"gossipnode/DB_OPs/thebegateway"
	"gossipnode/consensushash"
)

// fakeAccounts is an in-memory accounts table keyed by stored address.
type fakeAccounts struct {
	mu   sync.Mutex
	rows map[string]thebegateway.AccountLeafRecord
	fail bool
}

func (f *fakeAccounts) leaves(a string) ([]thebegateway.AccountLeafRecord, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail {
		return nil, errors.New("read failed")
	}
	var out []thebegateway.AccountLeafRecord
	for k, r := range f.rows {
		if strings.ToLower(k) == a {
			out = append(out, r)
		}
	}
	return out, nil
}

func (f *fakeAccounts) full(context.Context) (*consensushash.LtHash, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	keys := make([]string, 0, len(f.rows))
	for k := range f.rows {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var acc consensushash.LtHash
	for _, k := range keys {
		acc.Add(accountLeafBytesOf(f.rows[k]))
	}
	return &acc, nil
}

func (f *fakeAccounts) set(addr, bal string, n uint64) {
	f.mu.Lock()
	f.rows[addr] = thebegateway.AccountLeafRecord{Address: addr, BalanceWei: bal, TxNonce: n, TxCountSent: n}
	f.mu.Unlock()
}

func (f *fakeAccounts) del(addr string) {
	f.mu.Lock()
	delete(f.rows, addr)
	f.mu.Unlock()
}

func newTestTracker(f *fakeAccounts) *fpV2Tracker {
	t := newFPV2Tracker()
	t.readLeaves = f.leaves
	t.fullAccounts = f.full
	return t
}

func addrN(i int) string { return fmt.Sprintf("0x%040X", i) } // stored upper-case hex

// The incremental accumulator equals a full recompute after random creates,
// updates, deletes and skipped writes (the SQL last-write-wins gate), with a
// settle after every "block".
func TestFPV2Tracker_IncrementalEqualsFull(t *testing.T) {
	f := &fakeAccounts{rows: map[string]thebegateway.AccountLeafRecord{}}
	for i := 0; i < 20; i++ {
		f.set(addrN(i), "100", 0)
	}
	tr := newTestTracker(f)
	ctx := context.Background()
	if _, st, err := tr.settle(ctx); err != nil || !st.Full {
		t.Fatalf("first settle must seed in full: %+v %v", st, err)
	}

	r := rand.New(rand.NewSource(3))
	for block := 0; block < 200; block++ {
		for w := 0; w < 1+r.Intn(15); w++ {
			a := addrN(r.Intn(40))
			after := tr.BeforeAccountWrite(a)
			switch r.Intn(4) {
			case 0:
				f.del(a)
			case 1:
				// skipped by the LWW gate: nothing changes
			default:
				f.set(a, fmt.Sprint(r.Intn(1000)), uint64(r.Intn(9)))
			}
			after()
		}
		got, st, err := tr.settle(ctx)
		if err != nil || st.Full {
			t.Fatalf("block %d: settle %+v %v", block, st, err)
		}
		want, _ := f.full(ctx)
		if got.Sum() != want.Sum() {
			t.Fatalf("block %d: incremental differs from the full recompute", block)
		}
	}
}

// Writes before the first settle are covered by the seeding recompute; a
// write whose old leaf cannot be read makes the next settle recompute in full
// instead of producing a wrong value.
func TestFPV2Tracker_SeedAndDirty(t *testing.T) {
	f := &fakeAccounts{rows: map[string]thebegateway.AccountLeafRecord{}}
	tr := newTestTracker(f)
	ctx := context.Background()

	after := tr.BeforeAccountWrite(addrN(1)) // not seeded yet: nothing recorded
	f.set(addrN(1), "5", 1)
	after()
	got, st, err := tr.settle(ctx)
	want, _ := f.full(ctx)
	if err != nil || !st.Full || got.Sum() != want.Sum() {
		t.Fatalf("seed must include writes before it: %+v %v", st, err)
	}

	f.fail = true
	after = tr.BeforeAccountWrite(addrN(2))
	f.fail = false
	f.set(addrN(2), "7", 2)
	after()
	got, st, err = tr.settle(ctx)
	want, _ = f.full(ctx)
	if err != nil || !st.Full || got.Sum() != want.Sum() {
		t.Fatalf("an unreadable old leaf must force a full recompute: %+v %v", st, err)
	}

	tr.MarkDirty("direct SQL rewrite")
	f.rows[addrN(1)] = thebegateway.AccountLeafRecord{Address: addrN(1), BalanceWei: "6", TxNonce: 9, TxCountSent: 9}
	got, st, err = tr.settle(ctx)
	want, _ = f.full(ctx)
	if err != nil || !st.Full || st.Reason != "direct SQL rewrite" || got.Sum() != want.Sum() {
		t.Fatalf("MarkDirty must force a full recompute: %+v %v", st, err)
	}
}

// Concurrent writers and settles never lose a change (run with -race).
func TestFPV2Tracker_Concurrent(t *testing.T) {
	f := &fakeAccounts{rows: map[string]thebegateway.AccountLeafRecord{}}
	tr := newTestTracker(f)
	ctx := context.Background()
	if _, _, err := tr.settle(ctx); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				a := addrN(g*1000 + i%17)
				after := tr.BeforeAccountWrite(a)
				f.set(a, fmt.Sprint(i), uint64(i))
				after()
				if i%25 == 0 {
					if _, _, err := tr.settle(ctx); err != nil {
						t.Error(err)
					}
				}
			}
		}(g)
	}
	wg.Wait()
	got, _, err := tr.settle(ctx)
	want, _ := f.full(ctx)
	if err != nil || got.Sum() != want.Sum() {
		t.Fatalf("concurrent writes lost a change: %v", err)
	}
}

func TestAddressJustBelow(t *testing.T) {
	for in, want := range map[string]string{
		"0x0000000000000000000000000000000000000001": "0x0000000000000000000000000000000000000000",
		"0x0000000000000000000000000000000000000100": "0x00000000000000000000000000000000000000ff",
		"0x0000000000000000000000000000000000000000": "0x",
	} {
		if got := addressJustBelow(in); got != want {
			t.Errorf("addressJustBelow(%s) = %s, want %s", in, got, want)
		}
	}
}
