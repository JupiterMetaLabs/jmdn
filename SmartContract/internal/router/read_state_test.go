package router

import (
	"context"
	"testing"

	contractDB "gossipnode/DB_OPs/contractDB"
	"gossipnode/SmartContract/internal/evm"
	"gossipnode/SmartContract/proto"

	"github.com/JupiterMetaLabs/ThebeDB/pkg/kv"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/vm"
)

// A storage slot or contract code committed after the router first read it is
// served at its new value: reads use a fresh StateDB, never the router's
// long-lived one, whose per-object cache is not invalidated by commits.
func TestStorageAndCodeReadsAreNotStale(t *testing.T) {
	store, err := kv.NewStore(kv.Config{Backend: kv.BackendBadger, Path: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	newDB := func() *contractDB.ContractDB {
		return contractDB.NewContractDB(nil, contractDB.NewKVStateRepository(store, nil))
	}
	longLived := newDB()
	r := &Router{stateDB: longLived, newState: func() (contractDB.StateDB, error) { return newDB(), nil }}

	addr := common.HexToAddress("0x7777777777777777777777777777777777777777")
	slot := common.HexToHash("0x01")
	ctx := context.Background()

	// First read: slot unset, no code. Warm the long-lived cache too.
	if v, err := r.GetStorage(ctx, addr.Hex(), slot.Hex()); err != nil || v != hexutil.Encode(common.Hash{}.Bytes()) {
		t.Fatalf("unset slot: %s %v", v, err)
	}
	_ = longLived.GetState(addr, slot)
	_ = longLived.GetCode(addr)

	// A block commits a new value and code.
	w := newDB()
	w.CreateAccount(addr)
	w.SetCode(addr, common.Hex2Bytes("6060604052"), 0)
	want := common.HexToHash("0xabcdef")
	w.SetState(addr, slot, want)
	if _, err := w.CommitToDB(false); err != nil {
		t.Fatal(err)
	}

	if got := longLived.GetState(addr, slot); got == want {
		t.Skip("long-lived StateDB is no longer stale; the test premise changed")
	}
	if v, err := r.GetStorage(ctx, addr.Hex(), slot.Hex()); err != nil || v != hexutil.Encode(want.Bytes()) {
		t.Fatalf("eth_getStorageAt must see the committed value, got %s %v", v, err)
	}
	code, _, _, err := r.GetContractCode(ctx, addr.Hex())
	if err != nil || code != "0x6060604052" {
		t.Fatalf("code deployed after the first read must be served, got %s %v", code, err)
	}
}

// eth_call's simulation returns the revert payload with the error, so the
// caller can decode the reason.
func TestExecuteContractReturnsRevertData(t *testing.T) {
	store, err := kv.NewStore(kv.Config{Backend: kv.BackendBadger, Path: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	newDB := func() *contractDB.ContractDB {
		return contractDB.NewContractDB(nil, contractDB.NewKVStateRepository(store, nil))
	}
	r := &Router{executor: evm.NewEVMExecutor(7000700), newState: func() (contractDB.StateDB, error) { return newDB(), nil }}

	// Runtime code: copy the Error("no") payload appended after the 12-byte
	// prefix into memory and REVERT with it.
	payload := common.FromHex("08c379a0" +
		"0000000000000000000000000000000000000000000000000000000000000020" +
		"0000000000000000000000000000000000000000000000000000000000000002" +
		"6e6f000000000000000000000000000000000000000000000000000000000000")
	code := append(common.FromHex("6064600c600039"+"60646000fd"), payload...)
	addr := common.HexToAddress("0x8888888888888888888888888888888888888888")
	w := newDB()
	w.CreateAccount(addr)
	w.SetCode(addr, code, 0)
	if _, err := w.CommitToDB(false); err != nil {
		t.Fatal(err)
	}

	res, err := r.ExecuteContract(context.Background(), &proto.ExecuteContractRequest{
		Caller:          "0x1111111111111111111111111111111111111111",
		ContractAddress: addr.Hex(),
		Input:           "0x",
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Success || res.Error != vm.ErrExecutionReverted.Error() {
		t.Fatalf("want a revert, got success=%v error=%q", res.Success, res.Error)
	}
	if res.ReturnData != hexutil.Encode(payload) {
		t.Fatalf("the revert payload must be returned, got %s", res.ReturnData)
	}
}
