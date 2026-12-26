package DB_OPs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
)

// recordHandle is redoHandle with contract state in the same map and a write
// that fails: number failAt on, for failFor writes (0 = for good).
type recordHandle struct {
	*redoHandle
	n, failAt, failFor int
}

func (r *recordHandle) fails() bool {
	r.n++
	return r.failAt > 0 && r.n >= r.failAt && (r.failFor == 0 || r.n < r.failAt+r.failFor)
}

func (r *recordHandle) PutSyncKV(key string, value []byte) error {
	if r.fails() {
		return errors.New("injected")
	}
	return r.redoHandle.PutSyncKV(key, value)
}

func newRecordHandle(t *testing.T, partSize int) *recordHandle {
	t.Helper()
	h := &recordHandle{redoHandle: newRedoHandle(t, redoAddr, "100")}
	SetGlobalHandle(h)
	SetContractStateWriter(ContractStateWriterFor(func(k, v []byte) error {
		if h.fails() {
			return errors.New("injected")
		}
		h.kv[string(k)] = append([]byte{}, v...)
		return nil
	}))
	prev := txApplyPartSize
	txApplyPartSize = partSize
	t.Cleanup(func() { txApplyPartSize = prev; SetContractStateWriter(nil) })
	h.kv["contract:storage:c:0"] = []byte("5")
	h.kv["contract:storage:c:1"] = []byte("old")
	return h
}

func counterApply() *ContractTxApply {
	return &ContractTxApply{
		TxHash: "0xc1", AppliedAt: 9,
		State: []ContractStateOp{
			{Key: []byte("contract:storage:c:0"), Value: []byte("6")},
			{Key: []byte("contract:storage:c:1"), Value: []byte{}},
			{Key: []byte("contract:code:c"), Value: bytes.Repeat([]byte{0, 0xff}, 300)},
		},
		Docs: []*Account{{Address: redoAddr, Balance: "90"}},
	}
}

func (r *recordHandle) snapshot() string {
	return fmt.Sprintf("%s|%q|%x|%s|%q", r.kv["contract:storage:c:0"], r.kv["contract:storage:c:1"],
		r.kv["contract:code:c"], r.accounts[redoAddr.Hex()].Balance, r.kv[TxProcessedKey("0xc1")])
}

func (r *recordHandle) assertRecordGone(t *testing.T, when string) {
	t.Helper()
	for k, v := range r.kv {
		if (k == txApplyRedoKey || strings.HasPrefix(k, txApplyPartKeyPrefix)) && len(v) != 0 {
			t.Errorf("%s: %s still holds %d bytes", when, k, len(v))
		}
	}
}

// At every write, with the record inline and split over parts: either nothing
// was applied and the caller is told so, or the transaction is completed in full
// by the next apply or by boot recovery. Never half of it.
func TestApplyContractTx_FailureAtEveryWrite(t *testing.T) {
	for _, partSize := range []int{512 << 10, 200} {
		h := newRecordHandle(t, partSize)
		before := h.snapshot()
		if _, err := ApplyContractTx(counterApply()); err != nil {
			t.Fatal(err)
		}
		done := h.snapshot()
		writes := h.n
		h.assertRecordGone(t, "after success")
		if partSize == 200 && writes < 10 {
			t.Fatalf("the record was not split: %d writes", writes)
		}
		pendings := 0
		for at := 1; at <= writes; at++ {
			for _, atBoot := range []bool{false, true} {
				h := newRecordHandle(t, partSize)
				h.failAt = at
				_, err := ApplyContractTx(counterApply())
				h.failAt = 0
				label := fmt.Sprintf("part size %d, write %d", partSize, at)
				if err == nil {
					// Only emptying a spent part may fail silently.
					if h.snapshot() != done {
						t.Errorf("%s: reported success on incomplete state", label)
					}
					continue
				}
				if !errors.Is(err, ErrContractApplyPending) {
					if h.snapshot() != before {
						t.Errorf("%s: reported as not applied, but the state changed: %v", label, err)
					}
					continue
				}
				if len(h.kv[txApplyRedoKey]) == 0 {
					// The store failed both the record and its erasure, so it
					// was assumed present. It is not: nothing was applied, and
					// completing finds nothing to do.
					if got, err := CompletePendingContractApply(); err != nil || got != "" || h.snapshot() != before {
						t.Errorf("%s: no record on disk, but complete = %q, %v", label, got, err)
					}
					continue
				}
				pendings++
				// While it is pending, nothing else may commit or drop it.
				if err := ApplyTxAtomic(nil, []*Account{{Address: redoAddr, Balance: "1"}}, "0xother", 1); !errors.Is(err, ErrContractApplyPending) {
					t.Errorf("%s: another apply was not refused: %v", label, err)
				}
				if err := DiscardPendingTxApply(); !errors.Is(err, ErrContractApplyPending) {
					t.Errorf("%s: a rollback could drop the record: %v", label, err)
				}
				complete := CompletePendingContractApply
				if atBoot {
					complete = RecoverPendingTxApply
				}
				if got, err := complete(); err != nil || got != "0xc1" {
					t.Fatalf("%s: complete = %q, %v", label, got, err)
				}
				if h.snapshot() != done {
					t.Errorf("%s: completed state is wrong: %s", label, h.snapshot())
				}
				h.assertRecordGone(t, label)
				if got, err := complete(); err != nil || got != "" {
					t.Errorf("%s: a second completion = %q, %v; want nothing to do", label, got, err)
				}
			}
		}
		if pendings == 0 {
			t.Fatal("no failure left the record pending")
		}
	}
}

// pendingHandle leaves a record behind, as a crash right after saving it.
func pendingHandle(t *testing.T, partSize int) *recordHandle {
	t.Helper()
	h := newRecordHandle(t, partSize)
	if saved, err := saveContractRecord(h, counterApply()); err != nil || !saved {
		t.Fatalf("save: %v, %v", saved, err)
	}
	return h
}

// A binary that predates the contract form decodes the record with
// readTxApplyRedo. It must reject it, so it refuses to start rather than write
// the accounts without the contract state.
func TestContractRecord_OlderBinaryRefuses(t *testing.T) {
	for _, partSize := range []int{512 << 10, 200} {
		h := pendingHandle(t, partSize)
		if r, err := readTxApplyRedo(h); err == nil {
			t.Fatalf("part size %d: the older reader accepted the record: %+v", partSize, r)
		}
	}
}

func TestContractRecord_DamagedOrUnknownFailsClosed(t *testing.T) {
	check := func(name string, h *recordHandle) {
		t.Helper()
		before := h.snapshot()
		if _, err := RecoverPendingTxApply(); err == nil {
			t.Errorf("%s: recovery must fail", name)
		}
		if h.snapshot() != before {
			t.Errorf("%s: recovery wrote state", name)
		}
	}
	h := pendingHandle(t, 200)
	h.kv[txApplyPartKey(1)] = []byte("garbage")
	check("damaged part", h)

	h = pendingHandle(t, 200)
	delete(h.kv, txApplyPartKey(0))
	check("missing part", h)

	h = pendingHandle(t, 512<<10)
	h.kv[txApplyRedoKey] = bytes.Replace(h.kv[txApplyRedoKey], []byte(`"version":2`), []byte(`"version":3`), 1)
	check("newer version", h)

	h = pendingHandle(t, 512<<10)
	SetContractStateWriter(nil)
	check("no contract state writer", h)
}

// A record may only write contract keys: anything else is refused before the
// record is saved.
func TestApplyContractTx_RefusesInvalid(t *testing.T) {
	h := newRecordHandle(t, 512<<10)
	before := h.snapshot()
	foreign := counterApply()
	foreign.State[0].Key = []byte("sync-state:tx_processed:0x1")
	noDocs := counterApply()
	noDocs.Docs = nil
	noHash := counterApply()
	noHash.TxHash = ""
	for i, a := range []*ContractTxApply{foreign, noDocs, noHash} {
		if _, err := ApplyContractTx(a); err == nil || errors.Is(err, ErrContractApplyPending) {
			t.Errorf("case %d: err = %v, want a plain refusal", i, err)
		}
	}
	if h.snapshot() != before || len(h.kv[txApplyRedoKey]) != 0 {
		t.Fatal("a refused apply wrote something")
	}
}

// The older, account-only record still recovers exactly as before.
func TestCompletePendingContractApply_IgnoresAccountRecord(t *testing.T) {
	h := newRecordHandle(t, 512<<10)
	h.kv[txApplyRedoKey] = []byte(`{"tx_hash":"0xbb","applied_at":7,"docs":[{"address":"` + common.Address(redoAddr).Hex() + `","balance":"90"}]}`)
	if got, err := CompletePendingContractApply(); err != nil || got != "" {
		t.Fatalf("= %q, %v; want no contract tx", got, err)
	}
	if got, err := RecoverPendingTxApply(); err != nil || got != "0xbb" {
		t.Fatalf("recover = %q, %v", got, err)
	}
}

// laterThanAnyWrite is a sync timestamp that wins the last-writer-wins merge: the
// store stamps every account write with the time of the write.
func laterThanAnyWrite() int64 { return time.Now().Add(time.Hour).UnixNano() }

func syncedAccount(balance string, updatedAt int64) []struct {
	Key   string
	Value []byte
} {
	val, err := json.Marshal(&Account{Address: redoAddr, Balance: balance, UpdatedAt: updatedAt})
	if err != nil {
		panic(err)
	}
	return []struct {
		Key   string
		Value []byte
	}{{Key: Prefix + redoAddr.Hex(), Value: val}}
}

// An account sync that arrives while a contract transaction is pending first
// completes it, then merges on top of its result. Completing it afterwards would
// write the recorded, older balance over the synced one.
func TestBatchRestoreAccounts_CompletesPendingRecordFirst(t *testing.T) {
	h := pendingHandle(t, 512<<10)
	if err := BatchRestoreAccounts(context.Background(), nil, syncedAccount("777", laterThanAnyWrite())); err != nil {
		t.Fatal(err)
	}
	h.assertRecordGone(t, "after the sync")
	if string(h.kv["contract:storage:c:0"]) != "6" || h.kv[TxProcessedKey("0xc1")] == nil {
		t.Error("the pending transaction was not completed")
	}
	if got := h.accounts[redoAddr.Hex()].Balance; got != "777" {
		t.Errorf("balance = %s, want the synced 777", got)
	}
	if got, err := CompletePendingContractApply(); err != nil || got != "" {
		t.Errorf("nothing may be left to complete: %q, %v", got, err)
	}
}

// If the transaction cannot be completed the batch fails and writes nothing, so
// the sync worker keeps it and retries.
func TestBatchRestoreAccounts_FailsWhileRecordCannotComplete(t *testing.T) {
	h := pendingHandle(t, 512<<10)
	h.failAt = 1
	if err := BatchRestoreAccounts(context.Background(), nil, syncedAccount("777", laterThanAnyWrite())); !errors.Is(err, ErrContractApplyPending) {
		t.Fatalf("err = %v, want ErrContractApplyPending", err)
	}
	if got := h.accounts[redoAddr.Hex()].Balance; got != "100" {
		t.Fatalf("balance = %s: the batch wrote under a pending transaction", got)
	}
}

// The check and the write are one step: a record saved by a block apply that
// holds the state-apply lock is seen, however the two interleave.
func TestBatchRestoreAccounts_WaitsForTheApplyInProgress(t *testing.T) {
	h := newRecordHandle(t, 512<<10)
	LockStateApply()
	done := make(chan error, 1)
	go func() {
		done <- BatchRestoreAccounts(context.Background(), nil, syncedAccount("777", laterThanAnyWrite()))
	}()
	select {
	case err := <-done:
		UnlockStateApply()
		t.Fatalf("the sync did not wait for the block apply in progress (err %v)", err)
	case <-time.After(100 * time.Millisecond):
	}
	if _, err := saveContractRecord(h, counterApply()); err != nil {
		t.Fatal(err)
	}
	UnlockStateApply()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	h.assertRecordGone(t, "after the sync")
	if got := h.accounts[redoAddr.Hex()].Balance; got != "777" {
		t.Fatalf("balance = %s, want the synced 777", got)
	}
}
