package DB_OPs

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"gossipnode/DB_OPs/thebegateway"
	"gossipnode/consensushash"
)

type memKV struct {
	mu sync.Mutex
	m  map[string][]byte
}

func (k *memKV) GetSyncKV(key string) ([]byte, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.m[key], nil
}
func (k *memKV) PutSyncKV(key string, v []byte) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.m[key] = v
	return nil
}

type fakeContracts struct {
	rw       sync.RWMutex
	acc      *consensushash.LtHash
	unseeded int
}

func (f *fakeContracts) Settle() (*consensushash.LtHash, bool, string, error) {
	f.rw.Lock()
	defer f.rw.Unlock()
	return f.SettleLocked()
}
func (f *fakeContracts) SettleLocked() (*consensushash.LtHash, bool, string, error) {
	if f.acc == nil {
		var a consensushash.LtHash
		a.Add([]byte("contract"))
		f.acc = &a
		c := a
		return &c, true, "seed", nil
	}
	c := *f.acc
	return &c, false, "", nil
}
func (f *fakeContracts) Accumulator() *consensushash.LtHash { return f.acc }
func (f *fakeContracts) Lock()                              { f.rw.Lock() }
func (f *fakeContracts) Unlock()                            { f.rw.Unlock() }
func (f *fakeContracts) UnseededCommitsLocked() int         { return f.unseeded }
func (f *fakeContracts) RestoreLocked(a *consensushash.LtHash) {
	c := *a
	f.acc = &c
}

// installSnapshotTest wires a tracker over a fake accounts table, a fake
// contract part, a memory sync KV and a settable tip.
func installSnapshotTest(t *testing.T) (*fakeAccounts, *memKV, *fakeContracts, *uint64) {
	t.Helper()
	f := &fakeAccounts{rows: map[string]thebegateway.AccountLeafRecord{}}
	f.set(addrN(1), "10", 1)
	kv := &memKV{m: map[string][]byte{}}
	fc := &fakeContracts{}
	tip := uint64(100)
	prevT, prevC, prevKV, prevTip := fpV2, contractsV2, syncKV, currentTip
	fpV2 = newTestTracker(f)
	contractsV2 = fc
	syncKV = func() (redoStore, error) { return kv, nil }
	currentTip = func() (uint64, string, error) { return tip, "0xhash", nil }
	t.Cleanup(func() { fpV2, contractsV2, syncKV, currentTip = prevT, prevC, prevKV, prevTip })
	return f, kv, fc, &tip
}

// Saved at shutdown, restored at the next start when the tip is unchanged,
// and used at most once.
func TestSnapshot_SaveRestoreOnce(t *testing.T) {
	f, kv, fc, _ := installSnapshotTest(t)
	ctx := context.Background()
	want, _, err := settleAllV2(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := SaveStateFingerprintV2Snapshot(ctx); err != nil {
		t.Fatal(err)
	}
	thawStateFingerprintV2()

	// New process: empty trackers.
	fpV2 = newTestTracker(f)
	fc.acc = nil
	ok, err := RestoreStateFingerprintV2Snapshot()
	if err != nil || !ok {
		t.Fatalf("restore at the same tip: ok=%v err=%v", ok, err)
	}
	got, st, err := settleAllV2(ctx)
	if err != nil || st.Full || st.ContractsFull || got.Sum() != want.Sum() {
		t.Fatalf("restored value differs or recomputed: %+v %v", st, err)
	}
	if len(kv.m[fpV2SnapshotKey]) != 0 {
		t.Fatal("a used snapshot must be deleted")
	}
	if ok, _ := RestoreStateFingerprintV2Snapshot(); ok {
		t.Fatal("a snapshot must never be used twice")
	}
}

// A snapshot for another tip is discarded: the chain moved, so recompute.
func TestSnapshot_TipMovedRecomputes(t *testing.T) {
	f, kv, _, tip := installSnapshotTest(t)
	ctx := context.Background()
	if _, _, err := settleAllV2(ctx); err != nil {
		t.Fatal(err)
	}
	if err := SaveStateFingerprintV2Snapshot(ctx); err != nil {
		t.Fatal(err)
	}
	thawStateFingerprintV2()
	*tip = 101
	fpV2 = newTestTracker(f)
	if ok, err := RestoreStateFingerprintV2Snapshot(); ok || err != nil {
		t.Fatalf("moved tip must not restore: ok=%v err=%v", ok, err)
	}
	if len(kv.m[fpV2SnapshotKey]) != 0 {
		t.Fatal("a discarded snapshot must be deleted too")
	}
}

// Never seeded: nothing is saved (a save would recompute during shutdown).
func TestSnapshot_NotSeededSavesNothing(t *testing.T) {
	_, kv, _, _ := installSnapshotTest(t)
	if err := SaveStateFingerprintV2Snapshot(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(kv.m) != 0 {
		t.Fatal("an unseeded tracker must not save")
	}
}

// closeGated runs the before-close hook after block applies and the
// state-apply lock are held, and before ThebeDB closes.
func TestCloseGated_RunsBeforeCloseHook(t *testing.T) {
	var order []string
	prev := beforeThebeClose
	beforeThebeClose = func() { order = append(order, "hook") }
	t.Cleanup(func() { beforeThebeClose = prev })
	err := closeGated(
		func(_ time.Duration) bool { order = append(order, "blockApply"); return true },
		func(_ time.Duration) bool { order = append(order, "stateApply"); return true },
		nil,
		func() error { order = append(order, "close"); return nil },
		time.Second)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"blockApply", "stateApply", "hook", "close"}
	if len(order) != len(want) {
		t.Fatalf("order %v, want %v", order, want)
	}
	for i := range want {
		if order[i] != want[i] {
			t.Fatalf("order %v, want %v", order, want)
		}
	}
}

// Review: a write that lands after the trackers are enabled but before the
// restore makes the snapshot stale, so it is not used (full recompute).
func TestSnapshot_WriteBeforeRestoreRecomputes(t *testing.T) {
	f, _, fc, _ := installSnapshotTest(t)
	ctx := context.Background()
	if _, _, err := settleAllV2(ctx); err != nil {
		t.Fatal(err)
	}
	if err := SaveStateFingerprintV2Snapshot(ctx); err != nil {
		t.Fatal(err)
	}
	thawStateFingerprintV2()

	fpV2 = newTestTracker(f) // new process
	fc.acc = nil
	after := fpV2.BeforeAccountWrite(addrN(7)) // e.g. an outbox retry at startup
	f.set(addrN(7), "77", 7)
	after()
	if ok, err := RestoreStateFingerprintV2Snapshot(); ok || err != nil {
		t.Fatalf("a write before the restore must prevent it: ok=%v err=%v", ok, err)
	}
	got, st, err := settleAllV2(ctx)
	want, _ := f.full(ctx)
	if err != nil || !st.Full {
		t.Fatalf("must recompute in full: %+v %v", st, err)
	}
	var wantAll consensushash.LtHash
	wantAll.Combine(want)
	cacc, _, _, _ := fc.Settle()
	wantAll.Combine(cacc)
	if got.Sum() != wantAll.Sum() {
		t.Fatal("full recompute does not include the early write")
	}
}

// Review: at shutdown, a write already in progress finishes before the save
// and is in the snapshot; a write that arrives after the save waits (the
// locks are held until exit) instead of landing behind the snapshot.
func TestSnapshot_SaveWaitsForWritesAndHoldsLaterOnes(t *testing.T) {
	f, kv, _, _ := installSnapshotTest(t)
	ctx := context.Background()
	if _, _, err := settleAllV2(ctx); err != nil {
		t.Fatal(err)
	}

	after := fpV2.BeforeAccountWrite(addrN(5)) // write in progress
	saved := make(chan error, 1)
	go func() { saved <- SaveStateFingerprintV2Snapshot(ctx) }()
	select {
	case <-saved:
		t.Fatal("the save must wait for the write in progress")
	case <-time.After(50 * time.Millisecond):
	}
	f.set(addrN(5), "55", 5)
	after()
	if err := <-saved; err != nil {
		t.Fatal(err)
	}
	var snap fpV2Snapshot
	if err := json.Unmarshal(kv.m[fpV2SnapshotKey], &snap); err != nil {
		t.Fatal(err)
	}
	want, _ := f.full(ctx)
	if got, _ := consensushash.LtHashFromBytes(snap.Accounts); got.Sum() != want.Sum() {
		t.Fatal("the snapshot must include the write that was in progress")
	}

	late := make(chan struct{})
	go func() {
		a := fpV2.BeforeAccountWrite(addrN(6))
		a()
		close(late)
	}()
	select {
	case <-late:
		t.Fatal("a write after the save must wait (locks held until exit)")
	case <-time.After(50 * time.Millisecond):
	}
	thawStateFingerprintV2()
	<-late
}

// thawStateFingerprintV2 releases the locks SaveStateFingerprintV2Snapshot
// keeps. Tests only: in a node they are held until the process exits.
func thawStateFingerprintV2() {
	fpV2.rw.Unlock()
	if contractsV2 != nil {
		contractsV2.Unlock()
	}
}
