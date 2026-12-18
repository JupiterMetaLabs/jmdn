package contractDB

import (
	"math/big"
	"math/rand"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"gossipnode/consensushash"
)

// Host-gated (CGO): real ThebeDB store.
//   CGO_ENABLED=1 go test ./DB_OPs/contractDB/ -run ContractsV2

// The incremental contract accumulator equals a full FoldAllContractsV2 after
// random deploys, deletes, re-deploys, slot writes, slot zeroing and nonce
// changes, all written through KVStateBatch, with a settle after every block.
func TestContractsV2Tracker_IncrementalEqualsFull(t *testing.T) {
	store := newTestStore(t)
	repo := NewKVStateRepository(store, nil)
	tr := EnableContractsV2(store)
	t.Cleanup(func() { contractsV2 = nil })

	if _, full, _, err := tr.Settle(); err != nil || !full {
		t.Fatalf("first settle must seed in full: %v", err)
	}
	r := rand.New(rand.NewSource(11))
	addrs := make([]common.Address, 6)
	for i := range addrs {
		addrs[i] = common.BigToAddress(big.NewInt(int64(0xc0 + i)))
	}
	for block := 0; block < 150; block++ {
		b := repo.NewBatch().(*KVStateBatch)
		for op := 0; op < 1+r.Intn(10); op++ {
			a := addrs[r.Intn(len(addrs))]
			slot := common.BigToHash(big.NewInt(int64(r.Intn(8))))
			switch r.Intn(6) {
			case 0:
				_ = b.SaveCode(a, []byte{0x60, byte(r.Intn(4))})
			case 1:
				_ = b.DeleteCode(a)
			case 2:
				_ = b.SaveNonce(a, uint64(r.Intn(5)))
			case 3:
				_ = b.DeleteStorage(a, slot)
			default:
				_ = b.SaveStorage(a, slot, common.BigToHash(big.NewInt(int64(1+r.Intn(50)))))
			}
		}
		if err := b.Commit(); err != nil {
			t.Fatal(err)
		}
		_ = b.Close()

		got, full, _, err := tr.Settle()
		if err != nil || full {
			t.Fatalf("block %d: settle full=%v err=%v", block, full, err)
		}
		var want consensushash.LtHash
		if err := FoldAllContractsV2(store, &want); err != nil {
			t.Fatal(err)
		}
		if got.Sum() != want.Sum() {
			t.Fatalf("block %d: incremental contract part differs from the full fold", block)
		}
	}
}

// Restore seeds from a saved accumulator; MarkDirty forces a full recompute.
func TestContractsV2Tracker_RestoreAndDirty(t *testing.T) {
	store := newTestStore(t)
	tr := EnableContractsV2(store)
	t.Cleanup(func() { contractsV2 = nil })
	var saved consensushash.LtHash
	saved.Add([]byte("x"))
	tr.Lock()
	tr.RestoreLocked(&saved)
	tr.Unlock()
	if acc := tr.Accumulator(); acc == nil || acc.Sum() != saved.Sum() {
		t.Fatal("Restore must seed the accumulator")
	}
	tr.MarkDirty("test")
	got, full, reason, err := tr.Settle()
	var empty consensushash.LtHash
	if err != nil || !full || reason != "test" || got.Sum() != empty.Sum() {
		t.Fatalf("dirty settle must recompute from the store: full=%v reason=%q err=%v", full, reason, err)
	}
}
