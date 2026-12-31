package DB_OPs

import (
	"bytes"
	"encoding/json"
	"errors"
	"math/big"
	"reflect"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"gossipnode/config"
)

func testProducedBlock(proof int) *config.ZKBlock {
	from, to := common.HexToAddress("0xa1"), common.HexToAddress("0xb2")
	return &config.ZKBlock{
		BlockNumber: 7, BlockHash: common.HexToHash("0x07"), Timestamp: 5, CoinbaseAddr: &from, ZKVMAddr: &to,
		StarkProof: bytes.Repeat([]byte{0, 0xfe, 7}, proof), Commitment: []uint32{1, 2}, ProofHash: "p",
		CommitteeCertificate: `[{"peer":"x"}]`, Slot: 7, Period: 2, StateFingerprint: "",
		AccountNonces: []config.AccountNonce{{Address: to, Nonce: 9}},
		Transactions: []config.Transaction{
			{Hash: common.HexToHash("0xc1"), From: &from, To: &to, Value: big.NewInt(3), GasPrice: big.NewInt(1), Data: []byte{1}},
			{Hash: common.HexToHash("0xc2"), From: &from, To: nil, Value: new(big.Int).Lsh(big.NewInt(1), 200)},
		},
	}
}

// The record gives the block back exactly, whatever its size, and saving fails at
// any write without leaving a record that could be taken for a whole one.
func TestProducedBlock_RoundTripAndFailureAtEveryWrite(t *testing.T) {
	// Every field of the block must survive: a new one that JSON drops would be
	// lost by a restart.
	typ := reflect.TypeOf(config.ZKBlock{})
	for i := 0; i < typ.NumField(); i++ {
		if tag := typ.Field(i).Tag.Get("json"); tag == "-" {
			t.Errorf("ZKBlock.%s is not in the block's JSON: the produced-block record would lose it", typ.Field(i).Name)
		}
	}
	for _, proof := range []int{0, 1, 5000} {
		want := testProducedBlock(proof)
		wantJSON, _ := json.Marshal(want)
		for failAt := 0; ; failAt++ {
			h := newRecordHandle(t, 700)
			h.failAt, h.failFor = failAt, 1
			err := SaveProducedBlock(want)
			if failAt > 0 && err == nil {
				if failAt == 1 {
					t.Fatal("premise: no write failed")
				}
				break // past the last write
			}
			rec, rerr := RecordedProducedBlock()
			if rerr != nil {
				t.Fatal(rerr)
			}
			if err != nil {
				if rec != nil {
					t.Fatalf("proof %d, write %d failed: a record was left: %+v", proof, failAt, rec)
				}
				continue
			}
			if rec == nil || rec.Number != 7 || rec.Hash != want.BlockHash || rec.RollingBack {
				t.Fatalf("record = %+v", rec)
			}
			got, lerr := LoadProducedBlock()
			if lerr != nil {
				t.Fatal(lerr)
			}
			if gotJSON, _ := json.Marshal(got); !bytes.Equal(gotJSON, wantJSON) {
				t.Fatalf("proof %d: got %.300s\nwant %.300s", proof, gotJSON, wantJSON)
			}
			if len(want.StarkProof) == 0 != (len(got.StarkProof) == 0) {
				t.Fatal("proof lost")
			}
			// Another block's record is never replaced.
			other := testProducedBlock(0)
			other.BlockHash = common.HexToHash("0x08")
			if err := SaveProducedBlock(other); err == nil || !strings.Contains(err.Error(), "still recorded") {
				t.Fatalf("saved over a record: %v", err)
			}
			// A damaged part is noticed.
			h.kv[producedBlockPartKey(0)][3] ^= 1
			if _, err := LoadProducedBlock(); err == nil || !strings.Contains(err.Error(), "digest") {
				t.Fatalf("damaged record loaded: %v", err)
			}
		}
	}
}

// Whether the state holds the block is decided by the transactions this block
// applied, not by those that were applied before it.
func TestProducedBlockInState(t *testing.T) {
	h := newRecordHandle(t, 700)
	b := testProducedBlock(0)
	h.kv[TxProcessedKey(b.Transactions[0].Hash.String())] = []byte("5") // applied by an earlier block
	if err := SaveProducedBlock(b); err != nil {
		t.Fatal(err)
	}
	check := func(when string, want bool) {
		t.Helper()
		if in, err := ProducedBlockInState(b); err != nil || in != want {
			t.Fatalf("%s: in state = %v, %v; want %v", when, in, err, want)
		}
	}
	check("nothing applied", false)
	second := TxProcessedKey(b.Transactions[1].Hash.String())
	h.kv[second] = []byte("6")
	check("second tx applied", true)

	// A rollback of another block leaves the record alone; this block's marks it.
	if err := BeginBlockRollback(common.HexToHash("0x99")); err != nil {
		t.Fatal(err)
	}
	if rec, _ := RecordedProducedBlock(); rec.RollingBack {
		t.Fatal("another block's rollback marked the record")
	}
	h.failAt, h.failFor, h.n = 1, 1, 0
	if err := BeginBlockRollback(b.BlockHash); err == nil {
		t.Fatal("a rollback that could not be noted must not start")
	}
	if err := BeginBlockRollback(b.BlockHash); err != nil {
		t.Fatal(err)
	}
	if rec, _ := RecordedProducedBlock(); !rec.RollingBack {
		t.Fatal("the rollback was not noted")
	}
	h.kv[second] = []byte("-1")
	check("revoked", false)
	if err := ClearProducedBlock(); err != nil {
		t.Fatal(err)
	}
	if rec, err := RecordedProducedBlock(); rec != nil || err != nil {
		t.Fatalf("after clear: %+v, %v", rec, err)
	}
	if _, err := ProducedBlockInState(b); err == nil {
		t.Fatal("no record: the answer is unknown, not false")
	}
}

// A block is listed once its contract transaction succeeded, by the first write
// after the record, and the list stays short.
func TestBlockCommittedContractState(t *testing.T) {
	h := newRecordHandle(t, 512<<10)
	is := func(hash string) bool {
		t.Helper()
		in, err := BlockCommittedContractState(hash)
		if err != nil {
			t.Fatal(err)
		}
		return in
	}
	reverted := counterApply()
	reverted.BlockHash, reverted.State = "0xb0", nil
	if _, err := ApplyContractTx(reverted); err != nil || is("0xb0") {
		t.Fatalf("a reverted tx listed its block (%v)", err)
	}
	for i := range contractStateBlocksKept + 5 {
		a := counterApply()
		a.BlockHash, a.Success = common.BigToHash(big.NewInt(int64(i))).Hex(), true
		for range 2 { // two contract txs of one block list it once
			if _, err := ApplyContractTx(a); err != nil {
				t.Fatal(err)
			}
		}
		if !is(a.BlockHash) {
			t.Fatalf("block %d not listed", i)
		}
	}
	if blocks, _ := contractStateBlocks(h); len(blocks) != contractStateBlocksKept || is(common.BigToHash(big.NewInt(0)).Hex()) {
		t.Fatalf("%d blocks listed, want the latest %d", len(blocks), contractStateBlocksKept)
	}
	h.kv[contractStateBlocksKey] = []byte("{")
	if _, err := BlockCommittedContractState("0xb0"); err == nil {
		t.Fatal("an unreadable list must be an error")
	}
}

// Blocks with different hashes apply in parallel. A contract transaction another
// block left recorded must not stop this block's rollback: it is completed
// first. A record of this block itself is never completed by its own rollback.
func TestBeginBlockRollback_CompletesAnotherBlocksContractTx(t *testing.T) {
	this, other := common.HexToHash("0xa1"), common.HexToHash("0xb2")
	for _, tc := range []struct {
		name     string
		recordOf common.Hash
		failAt   int
		wantErr  bool
	}{
		{"another block's record", other, 0, false},
		{"this block's own record", this, 0, true},
		{"another block's record that cannot be completed", other, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newRecordHandle(t, 512<<10)
			a := counterApply()
			a.BlockHash, a.Success = tc.recordOf.Hex(), true
			if saved, err := saveContractRecord(h, a); err != nil || !saved {
				t.Fatalf("save: %v, %v", saved, err)
			}
			h.n, h.failAt = 0, tc.failAt
			err := BeginBlockRollback(this)
			pending, perr := pendingContractTx(h)
			if perr != nil {
				t.Fatal(perr)
			}
			if tc.wantErr {
				if !errors.Is(err, ErrContractApplyPending) || pending == nil {
					t.Fatalf("err=%v pending=%v; want ErrContractApplyPending and the record kept", err, pending != nil)
				}
				return
			}
			if err != nil || pending != nil {
				t.Fatalf("err=%v pending=%v; want the record completed and the rollback free to run", err, pending != nil)
			}
			if got := string(h.kv["contract:storage:c:0"]); got != "6" {
				t.Fatalf("contract state %q, want the recorded 6", got)
			}
			if done, _ := BlockCommittedContractState(other.Hex()); !done {
				t.Fatal("the other block is not listed as having committed contract state")
			}
		})
	}
}

// A block whose rollback completed but whose record could not be cleared is
// marked unapplied, so the next start can drop it. Another block's record is
// left alone.
func TestMarkProducedBlockUnapplied(t *testing.T) {
	newRecordHandle(t, 700)
	b := testProducedBlock(0)
	if err := SaveProducedBlock(b); err != nil {
		t.Fatal(err)
	}
	if err := BeginBlockRollback(b.BlockHash); err != nil {
		t.Fatal(err)
	}
	if err := MarkProducedBlockUnapplied(common.HexToHash("0x99")); err != nil {
		t.Fatal(err)
	}
	if rec, _ := RecordedProducedBlock(); rec.Unapplied {
		t.Fatal("marking another block changed this record")
	}
	if err := MarkProducedBlockUnapplied(b.BlockHash); err != nil {
		t.Fatal(err)
	}
	rec, err := RecordedProducedBlock()
	if err != nil || !rec.Unapplied || !rec.RollingBack || rec.Hash != b.BlockHash {
		t.Fatalf("record %+v, %v; want it marked unapplied, the rest kept", rec, err)
	}
	if got, err := LoadProducedBlock(); err != nil || got.BlockHash != b.BlockHash {
		t.Fatalf("load after marking: %v", err)
	}
}
