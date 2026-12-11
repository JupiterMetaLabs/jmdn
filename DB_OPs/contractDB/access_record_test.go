package contractDB

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/holiman/uint256"
)

func has(ks []StateKey, k StateKey) bool {
	for _, x := range ks {
		if x == k {
			return true
		}
	}
	return false
}

func TestStateReadsAndWrites(t *testing.T) {
	did := newMockDIDClient()
	a, b, c := common.HexToAddress("0xa1"), common.HexToAddress("0xb2"), common.HexToAddress("0xc3")
	did.setBalance(a, bigInt(10))
	db := newTestDB(t, did)
	slot := common.HexToHash("0x05")

	db.GetBalance(a)
	db.GetState(b, slot)
	db.Exist(c)
	db.SetState(b, common.HexToHash("0x06"), common.HexToHash("0x01"))
	db.AddBalance(c, uint256.NewInt(3), tracing.BalanceChangeTransfer)
	db.AddBalance(a, uint256.NewInt(0), tracing.BalanceChangeTransfer) // no change: not a write

	r := db.StateReads()
	for _, k := range []StateKey{
		{Addr: a, Kind: StateBalance},
		{Addr: b, Kind: StateSlot, Slot: slot},
		{Addr: c, Kind: StateExistence},
	} {
		if !has(r, k) {
			t.Fatalf("reads missing %+v: %+v", k, r)
		}
	}
	w := db.StateWrites()
	if !has(w, StateKey{Addr: b, Kind: StateSlot, Slot: common.HexToHash("0x06")}) || !has(w, StateKey{Addr: c, Kind: StateBalance}) {
		t.Fatalf("writes missing: %+v", w)
	}
	if has(w, StateKey{Addr: a, Kind: StateBalance}) {
		t.Fatalf("a zero-value credit is not a balance write: %+v", w)
	}
}

// Exist / Empty read only existence, and existence is written only when an
// account becomes empty or non-empty.
func TestStateExistence(t *testing.T) {
	did := newMockDIDClient()
	funded, fresh := common.HexToAddress("0xf1"), common.HexToAddress("0xf2")
	did.setBalance(funded, bigInt(10))
	db := newTestDB(t, did)

	db.Exist(funded)
	if r := db.StateReads(); len(r) != 1 || r[0] != (StateKey{Addr: funded, Kind: StateExistence}) {
		t.Fatalf("Exist must read existence only: %+v", r)
	}
	db.AddBalance(funded, uint256.NewInt(5), tracing.BalanceChangeTransfer) // 10 -> 15: still non-empty
	db.AddBalance(fresh, uint256.NewInt(1), tracing.BalanceChangeTransfer)  // 0 -> 1: becomes non-empty
	w := db.StateWrites()
	if has(w, StateKey{Addr: funded, Kind: StateExistence}) {
		t.Fatalf("a non-empty account staying non-empty is not an existence write: %+v", w)
	}
	if !has(w, StateKey{Addr: fresh, Kind: StateExistence}) {
		t.Fatalf("an account becoming non-empty is an existence write: %+v", w)
	}
}
