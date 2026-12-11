package contractDB

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/holiman/uint256"
)

// The SELFDESTRUCT opcode (go-ethereum, pre-Cancun) credits the beneficiary
// with BalanceIncreaseSelfdestruct unless it is the contract itself, then
// debits the contract with BalanceDecreaseSelfdestruct. These tests drive that
// exact call sequence.

func TestSelfBurns_SelfBeneficiaryIsRecorded(t *testing.T) {
	did := newMockDIDClient()
	c := common.HexToAddress("0xc0")
	did.setBalance(c, bigInt(7))
	db := newTestDB(t, did)

	bal := db.GetBalance(c)
	db.SubBalance(c, bal, tracing.BalanceDecreaseSelfdestruct)
	db.SelfDestruct(c)

	n, total := db.SelfBurns()
	if n != 1 || total.Uint64() != 7 {
		t.Fatalf("SelfBurns = (%d, %s), want (1, 7)", n, total)
	}
}

func TestSelfBurns_OtherBeneficiaryIsNotABurn(t *testing.T) {
	did := newMockDIDClient()
	c, ben := common.HexToAddress("0xc1"), common.HexToAddress("0xbe")
	did.setBalance(c, bigInt(7))
	db := newTestDB(t, did)

	bal := new(uint256.Int).Set(db.GetBalance(c))
	db.AddBalance(ben, bal, tracing.BalanceIncreaseSelfdestruct)
	db.SubBalance(c, bal, tracing.BalanceDecreaseSelfdestruct)
	db.SelfDestruct(c)

	if n, total := db.SelfBurns(); n != 0 || !total.IsZero() {
		t.Fatalf("SelfBurns = (%d, %s), want (0, 0)", n, total)
	}
	if got := db.GetBalance(ben).Uint64(); got != 7 {
		t.Fatalf("beneficiary balance %d, want 7", got)
	}
}

// A zero-balance self-beneficiary SELFDESTRUCT is still reported (count 1,
// total 0), so a caller can tell such a SELFDESTRUCT ran.
func TestSelfBurns_ZeroAmountStillCounted(t *testing.T) {
	db := newTestDB(t, newMockDIDClient())
	c := common.HexToAddress("0xc2")
	db.SubBalance(c, new(uint256.Int), tracing.BalanceDecreaseSelfdestruct)
	if n, total := db.SelfBurns(); n != 1 || !total.IsZero() {
		t.Fatalf("SelfBurns = (%d, %s), want (1, 0)", n, total)
	}
}

// A reverted call frame drops its burn, and the suicide flags with it.
func TestSelfBurns_RevertedFrameDropsBurnAndFlags(t *testing.T) {
	did := newMockDIDClient()
	c := common.HexToAddress("0xc3")
	did.setBalance(c, bigInt(9))
	db := newTestDB(t, did)

	snap := db.Snapshot()
	bal := new(uint256.Int).Set(db.GetBalance(c))
	db.SubBalance(c, bal, tracing.BalanceDecreaseSelfdestruct)
	db.SelfDestruct(c)
	if n, _ := db.SelfBurns(); n != 1 {
		t.Fatalf("before revert: %d burns, want 1", n)
	}
	db.RevertToSnapshot(snap)

	if n, total := db.SelfBurns(); n != 0 || !total.IsZero() {
		t.Fatalf("after revert SelfBurns = (%d, %s), want (0, 0)", n, total)
	}
	obj := db.getStateObject(c)
	if obj.suicided || obj.deleted {
		t.Fatalf("after revert suicided=%v deleted=%v, want both false", obj.suicided, obj.deleted)
	}
	if got := db.GetBalance(c).Uint64(); got != 9 {
		t.Fatalf("after revert balance %d, want 9", got)
	}
}

// A credit that is not part of a SELFDESTRUCT does not hide a later
// self-beneficiary debit.
func TestSelfBurns_PlainCreditDoesNotMask(t *testing.T) {
	db := newTestDB(t, newMockDIDClient())
	c, other := common.HexToAddress("0xc4"), common.HexToAddress("0xc5")
	db.AddBalance(other, uint256.NewInt(3), tracing.BalanceChangeTransfer)
	db.AddBalance(c, uint256.NewInt(4), tracing.BalanceChangeTransfer)
	db.SubBalance(c, uint256.NewInt(4), tracing.BalanceDecreaseSelfdestruct)
	if n, total := db.SelfBurns(); n != 1 || total.Uint64() != 4 {
		t.Fatalf("SelfBurns = (%d, %s), want (1, 4)", n, total)
	}
}

func bigInt(v int64) *big.Int { return big.NewInt(v) }

// Two SELFDESTRUCTs in one execution: the first pays another beneficiary, the
// second names itself. Only the second is a burn.
func TestSelfBurns_OtherThenSelf(t *testing.T) {
	did := newMockDIDClient()
	c1, c2, ben := common.HexToAddress("0xd1"), common.HexToAddress("0xd2"), common.HexToAddress("0xbe")
	did.setBalance(c1, bigInt(3))
	did.setBalance(c2, bigInt(4))
	db := newTestDB(t, did)

	b1 := new(uint256.Int).Set(db.GetBalance(c1))
	db.AddBalance(ben, b1, tracing.BalanceIncreaseSelfdestruct)
	db.SubBalance(c1, b1, tracing.BalanceDecreaseSelfdestruct)
	db.SelfDestruct(c1)

	b2 := new(uint256.Int).Set(db.GetBalance(c2))
	db.SubBalance(c2, b2, tracing.BalanceDecreaseSelfdestruct)
	db.SelfDestruct(c2)

	if n, total := db.SelfBurns(); n != 1 || total.Uint64() != 4 {
		t.Fatalf("SelfBurns = (%d, %s), want (1, 4)", n, total)
	}
}
