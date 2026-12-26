//go:build applygate

package BlockProcessing_test

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/JupiterMetaLabs/ThebeDB/pkg/kv"

	"gossipnode/DB_OPs"
	"gossipnode/DB_OPs/logstore"
	"gossipnode/DB_OPs/store"
	"gossipnode/config"
	"gossipnode/execbridge"
	"gossipnode/internal/applygate"
	"gossipnode/messaging/BlockProcessing"
)

// openCounterNode starts a store and applies the counter's deployment (block 1).
func openCounterNode(t *testing.T, ks *killSwitch) (*config.ZKBlock, common.Address) {
	t.Helper()
	BlockProcessing.ResetForRestartTest()
	closeNode, err := applygate.OpenHandle(t, t.TempDir(), applygate.FreshPGDatabase(t),
		func(s kv.Store) kv.Store { ks.Store = s; return ks })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeNode)
	seedGenesis(t)
	code, _ := hex.DecodeString(counterCode)
	b1 := makeBlock(t, 1, common.Hash{}, []config.Transaction{deployTx(acctA, 0, code)})
	mustApply(t)(b1)
	return b1, contractAddr(acctA, 0)
}

// Two contract transactions in one block, and one write that fails while the
// node keeps running. Whichever write it is, the block's logs end up with the
// indexes 0 and 1: never repeated, never skipped.
func TestContractApply_LogIndexesAfterFailedWrite(t *testing.T) {
	for at := 1; ; at++ {
		ks := &killSwitch{at: at, fail: 1}
		b1, counter := openCounterNode(t, ks)
		b2 := makeBlock(t, 2, b1.BlockHash, []config.Transaction{
			callTx(acctA, counter, 1, nil, big.NewInt(0)),
			callTx(acctB, counter, 0, nil, big.NewInt(0)),
		})
		ks.armed = true
		_, err := applyBlock(copyBlock(b2, ""))
		for i := 0; i < 3 && err != nil; i++ {
			_, err = applyBlock(copyBlock(b2, ""))
		}
		if ks.point == "" {
			break
		}
		if reason, _ := BlockProcessing.ApplyHaltReason(); reason != "" {
			continue // the store diverged: covered elsewhere
		}
		if err != nil {
			t.Fatalf("write %d (%s): %v", at, ks.point, err)
		}
		if len(ks.point) > 10 && ks.point[:10] == "put evmlog" {
			continue // the failed write was a log itself (best-effort)
		}
		logs, err := DB_OPs.StoredBlockLogs(context.Background(), store.LogFilter{FromBlock: 2, ToBlock: 2})
		if err != nil {
			t.Fatal(err)
		}
		if len(logs) != 2 || logs[0].TxIndex != 0 || logs[0].Index != 0 || logs[1].TxIndex != 1 || logs[1].Index != 1 {
			for _, l := range logs {
				t.Errorf("write %d (%s): tx %d has log index %d", at, ks.point, l.TxIndex, l.Index)
			}
		}
	}
}

// The same with three transactions and an eth_getLogs result cap of 1: after a
// failed write the index is read back from the block's stored logs, which are
// more than the cap. The read must not be capped, or the next log would repeat
// index 0.
func TestContractApply_LogIndexesPastTheResultCap(t *testing.T) {
	t.Cleanup(func() { logstore.SetLimits(2_000, 10_000, 2_000) })
	logstore.SetLimits(0, 1, 0)
	for at := 1; ; at++ {
		ks := &killSwitch{at: at, fail: 1}
		b1, counter := openCounterNode(t, ks)
		b2 := makeBlock(t, 2, b1.BlockHash, []config.Transaction{
			callTx(acctA, counter, 1, nil, big.NewInt(0)),
			callTx(acctB, counter, 0, nil, big.NewInt(0)),
			callTx(acctA, counter, 2, nil, big.NewInt(0)),
		})
		ks.armed = true
		_, err := applyBlock(copyBlock(b2, ""))
		for i := 0; i < 3 && err != nil; i++ {
			_, err = applyBlock(copyBlock(b2, ""))
		}
		if ks.point == "" {
			break
		}
		if reason, _ := BlockProcessing.ApplyHaltReason(); reason != "" {
			continue // the store diverged: covered elsewhere
		}
		if err != nil {
			t.Fatalf("write %d (%s): %v", at, ks.point, err)
		}
		if strings.HasPrefix(ks.point, "put evmlog") {
			continue // the failed write was a log itself (best-effort)
		}
		logs, err := DB_OPs.StoredBlockLogs(context.Background(), store.LogFilter{FromBlock: 2, ToBlock: 2, Uncapped: true})
		if err != nil {
			t.Fatal(err)
		}
		ok := len(logs) == 3
		for i := 0; ok && i < 3; i++ {
			ok = logs[i].TxIndex == uint(i) && logs[i].Index == uint(i)
		}
		if !ok {
			for _, l := range logs {
				t.Errorf("write %d (%s): tx %d has log index %d", at, ks.point, l.TxIndex, l.Index)
			}
		}
	}
}

// Reconciliation knows value transfers only. A stored block whose contract
// transaction is not marked applied must be left to the apply path, untouched;
// once the apply path has applied it there is nothing to refuse.
func TestRecon_LeavesContractTransactionsToTheApplyPath(t *testing.T) {
	ks := &killSwitch{}
	b1, counter := openCounterNode(t, ks)
	for name, tx := range map[string]config.Transaction{
		"call":   callTx(acctA, counter, 1, nil, big.NewInt(1000)),
		"deploy": deployTx(acctA, 1, []byte{0}),
	} {
		t.Run(name, func(t *testing.T) {
			b2 := makeBlock(t, 2, b1.BlockHash, []config.Transaction{callTx(acctB, acctA, 0, nil, big.NewInt(7)), tx})
			before := dumpState(t, ks.Store, []common.Address{acctA, acctB, counter})
			_, err := DB_OPs.ReconLoadedBlockForTest(b2)
			if !errors.Is(err, DB_OPs.ErrReconContractTx) {
				t.Errorf("recon of an unapplied contract tx: err = %v, want ErrReconContractTx", err)
			}
			if after := dumpState(t, ks.Store, []common.Address{acctA, acctB, counter}); after != before {
				t.Errorf("recon changed the state\nbefore:\n%s\nafter:\n%s", before, after)
			}
			if applied, _ := DB_OPs.IsMarkerApplied(nil, DB_OPs.TxProcessedKey(tx.Hash.String())); applied {
				t.Error("recon marked the contract tx applied: the apply path would skip it for good")
			}
		})
	}
	b2 := makeBlock(t, 2, b1.BlockHash, []config.Transaction{callTx(acctA, counter, 1, nil, big.NewInt(1000))})
	mustApply(t)(b2)
	if ok, err := DB_OPs.ReconLoadedBlockForTest(b2); err != nil || !ok {
		t.Errorf("recon of a block the apply path finished: %v, %v; want a no-op", ok, err)
	}
}

// Completing a recorded transaction that keeps failing becomes visible: block
// apply halts, with a reason that says a restart completes it. Recovery then
// does, and after the halt is cleared the block finishes normally.
func TestContractApply_HaltsWhenItCannotComplete(t *testing.T) {
	defer BlockProcessing.SetPendingHaltAfterForTest(0)()
	ks := &killSwitch{at: 2, fail: 1 << 30} // the record is saved, every later write fails
	b1, counter := openCounterNode(t, ks)
	b2 := makeBlock(t, 2, b1.BlockHash, []config.Transaction{callTx(acctA, counter, 1, nil, big.NewInt(1000))})
	ks.armed = true
	var err error
	attempts := 0
	for ; attempts < 10 && !errors.Is(err, BlockProcessing.ErrApplyHalted); attempts++ {
		_, err = applyBlock(copyBlock(b2, ""))
	}
	if attempts != 4 { // the first apply, then three completions
		t.Fatalf("halted after %d attempts, want 4: %v", attempts, err)
	}
	reason, _, serr := BlockProcessing.ApplyHaltStatus()
	if serr != nil || !strings.Contains(reason, "restart the node") || !strings.Contains(reason, "block 2") {
		t.Fatalf("halt reason = %q, %v", reason, serr)
	}

	// The store is healthy again and the node restarts.
	ks.armed = false
	if got, err := DB_OPs.RecoverPendingTxApply(); err != nil || got == "" {
		t.Fatalf("boot recovery = %q, %v", got, err)
	}
	if _, err := BlockProcessing.ClearApplyHalt(); err != nil {
		t.Fatal(err)
	}
	mustApply(t)(copyBlock(b2, ""))
	d, err := DB_OPs.GetAccount(nil, counter)
	if err != nil || d.Balance != "1000" {
		t.Fatalf("contract balance after recovery: %+v, %v; want 1000 once", d, err)
	}
}

// With contract execution off, block apply refuses a deployment: it charges
// nothing and marks nothing. Reconciliation must agree, not charge the sender
// and mark the deployment applied.
func TestRecon_RefusesDeploymentLikeTheApplyPathWithContractsOff(t *testing.T) {
	ks := &killSwitch{}
	b1, _ := openCounterNode(t, ks)
	on := execbridge.Get()
	execbridge.SetExecutor(nil)
	t.Cleanup(func() { execbridge.SetExecutor(on) })
	tx := deployTx(acctA, 1, []byte{0})
	b2 := makeBlock(t, 2, b1.BlockHash, []config.Transaction{tx})
	before := dumpState(t, ks.Store, []common.Address{acctA, acctB})
	if _, err := applyBlock(copyBlock(b2, "")); err == nil {
		t.Fatal("premise: the apply path refuses a deployment while contracts are off")
	}
	if _, err := DB_OPs.ReconLoadedBlockForTest(b2); !errors.Is(err, DB_OPs.ErrReconContractTx) {
		t.Errorf("recon: err = %v, want ErrReconContractTx", err)
	}
	if after := dumpState(t, ks.Store, []common.Address{acctA, acctB}); after != before {
		t.Errorf("state changed\nbefore:\n%s\nafter:\n%s", before, after)
	}
	if applied, _ := DB_OPs.IsMarkerApplied(nil, DB_OPs.TxProcessedKey(tx.Hash.String())); applied {
		t.Error("the deployment was marked applied")
	}
}

// Blocks with different hashes apply in parallel, so another block's contract
// transaction can be recorded but not yet written while this block fails and is
// rolled back. That record must not stop the rollback (or this block's applied
// transactions would stay in the state without the block): it is completed
// first, and this block is undone in full.
func TestRollback_AnotherBlocksPendingContractTxDoesNotStopIt(t *testing.T) {
	cleanup := buildHandle(t, t.TempDir())
	defer cleanup()
	seedGenesis(t)

	transfer := callTx(acctA, acctB, 0, nil, big.NewInt(5e17))
	blk := makeBlock(t, 1, common.Hash{}, []config.Transaction{transfer})
	pre := map[common.Address]string{}
	for _, a := range []common.Address{acctA, acctB} {
		d, err := DB_OPs.GetAccount(nil, a)
		if err != nil {
			t.Fatal(err)
		}
		pre[a] = fmt.Sprintf("%s/%d/%d", d.Balance, d.TxNonce, d.TxCountSent)
	}

	other := common.HexToHash("0xb0b")
	otherTx := common.HexToHash("0xb0b1").Hex()
	stateKey := []byte("contract:storage:0x00000000000000000000000000000000000000c0:0")
	otherAcct := common.HexToAddress("0x00000000000000000000000000000000000000c0")
	err := BlockProcessing.ProcessBlockTransactionsAndStore(context.Background(), blk, nil, func() error {
		if err := DB_OPs.SaveContractRecordForTest(&DB_OPs.ContractTxApply{
			TxHash: otherTx, AppliedAt: 1, BlockNumber: 1, BlockHash: other.Hex(), Success: true,
			State: []DB_OPs.ContractStateOp{{Key: stateKey, Value: []byte("7")}},
			Docs:  []*DB_OPs.Account{{Address: otherAcct, Balance: "1"}},
		}); err != nil {
			t.Fatal(err)
		}
		return errors.New("forced store failure")
	})
	if err == nil || errors.Is(err, BlockProcessing.ErrApplyHalted) {
		t.Fatalf("err=%v; want the store failure, rolled back, no halt", err)
	}

	for _, a := range []common.Address{acctA, acctB} {
		d, gerr := DB_OPs.GetAccount(nil, a)
		if gerr != nil {
			t.Fatal(gerr)
		}
		if got := fmt.Sprintf("%s/%d/%d", d.Balance, d.TxNonce, d.TxCountSent); got != pre[a] {
			t.Errorf("account %s = %s, want %s: the block was not rolled back", a.Hex(), got, pre[a])
		}
	}
	applied, ferr := DB_OPs.FilterProcessedTxMarkers([]string{transfer.Hash.String(), otherTx})
	if ferr != nil {
		t.Fatal(ferr)
	}
	if applied[transfer.Hash.String()] {
		t.Error("the rolled-back transfer is still marked applied")
	}
	if !applied[otherTx] {
		t.Error("the other block's recorded contract transaction was not completed")
	}
	if done, _ := DB_OPs.BlockCommittedContractState(other.Hex()); !done {
		t.Error("the other block is not listed as having committed contract state")
	}
	if d, gerr := DB_OPs.GetAccount(nil, otherAcct); gerr != nil || d.Balance != "1" {
		t.Errorf("the other block's account: %v, %v; want its recorded balance 1", d, gerr)
	}
}
