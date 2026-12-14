package contractDB

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/holiman/uint256"
)

// revertedSelfDestructCommit commits, through CommitToDB(false) as the
// apply-path executor does (SmartContract/evmexec ExecResult.CommitState), a tx
// whose inner frame ran SELFDESTRUCT on an existing contract and was reverted.
// keepDeleted leaves the object's deleted flag set after the revert, as
// suicideChange.revert did up to v3.0.0-beta.7.
func revertedSelfDestructCommit(t *testing.T, keepDeleted bool) (root common.Hash, code []byte, slot common.Hash, nonce uint64) {
	t.Helper()
	did := newMockDIDClient()
	c := common.HexToAddress("0xc7")
	did.setBalance(c, bigInt(9))
	repo := NewKVStateRepository(newTestKVStore(t), nil)
	key := common.Hash{31: 1}

	db := NewContractDB(did, repo)
	db.SetCode(c, []byte{0x60, 0x00, 0xff}, tracing.CodeChangeUnspecified)
	db.SetNonce(c, 1, tracing.NonceChangeUnspecified)
	db.SetState(c, key, common.Hash{31: 2})
	if _, err := db.CommitToDB(false); err != nil {
		t.Fatal(err)
	}

	db = NewContractDB(did, repo)
	db.SetState(c, key, common.Hash{31: 3}) // outer frame, kept
	snap := db.Snapshot()
	db.SubBalance(c, new(uint256.Int).Set(db.GetBalance(c)), tracing.BalanceDecreaseSelfdestruct)
	db.SelfDestruct(c)
	db.RevertToSnapshot(snap)
	if keepDeleted {
		db.getStateObject(c).deleted = true
	}
	root, err := db.CommitToDB(false)
	if err != nil {
		t.Fatal(err)
	}
	after := NewContractDB(did, repo)
	return root, after.GetCode(c), after.GetState(c, key), after.GetNonce(c)
}

// Restoring the deleted flag when a SELFDESTRUCT frame is reverted (since
// v3.0.0-beta.8) changes nothing the apply path commits: CommitToDB(false)
// never reads the flag (only deleteEmptyObjects does), so the commit digest and
// the stored code, storage and nonce equal those of beta.7, which left the
// flag set. This is why the restore needs no activation height. If the apply
// path ever commits with deleteEmptyObjects=true, this no longer holds and the
// change must be gated by a fleet-agreed height.
func TestRevertedSelfDestruct_ApplyCommitMatchesBeta7(t *testing.T) {
	r8, code8, slot8, nonce8 := revertedSelfDestructCommit(t, false)
	r7, code7, slot7, nonce7 := revertedSelfDestructCommit(t, true)
	if r8 != r7 {
		t.Fatalf("commit digest differs: restored %x, beta.7 %x", r8, r7)
	}
	if string(code8) != string(code7) || slot8 != slot7 || nonce8 != nonce7 {
		t.Fatalf("stored state differs: restored code=%x slot=%x nonce=%d, beta.7 code=%x slot=%x nonce=%d",
			code8, slot8, nonce8, code7, slot7, nonce7)
	}
	if len(code8) == 0 || slot8 != (common.Hash{31: 3}) || nonce8 != 1 {
		t.Fatalf("contract not kept: code=%x slot=%x nonce=%d", code8, slot8, nonce8)
	}
}
