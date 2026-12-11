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
		{Addr: c, Kind: StateBalance}, {Addr: c, Kind: StateNonce}, {Addr: c, Kind: StateCode},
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
