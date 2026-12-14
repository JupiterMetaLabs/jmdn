package Service

import (
	"context"
	"errors"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"gossipnode/DB_OPs"
	"gossipnode/DB_OPs/store"
	"gossipnode/DB_OPs/thebegateway"
	Utils "gossipnode/gETH/Facade/Service/utils"
)

// proofCountingStore holds one block (7) with two transactions and a proof,
// and counts proof reads. Other handle methods panic (nil embedded interface).
type proofCountingStore struct {
	store.ThebeHandle
	proofReads atomic.Int64
}

func (s *proofCountingStore) GetBlock(_ context.Context, n uint64) (*thebegateway.BlockRecord, error) {
	if n != 7 {
		return nil, errors.New("sql: no rows in result set")
	}
	return &thebegateway.BlockRecord{BlockNumber: 7, BlockHash: "0x" + "b7b7b7b7b7b7b7b7b7b7b7b7b7b7b7b7b7b7b7b7b7b7b7b7b7b7b7b7b7b7b7b7",
		ParentHash: "0x" + "b6b6b6b6b6b6b6b6b6b6b6b6b6b6b6b6b6b6b6b6b6b6b6b6b6b6b6b6b6b6b6b6",
		Timestamp:  time.Unix(1_765_000_007, 0).UTC(), GasLimit: 30_000_000, GasUsed: 42_000, Status: 1,
		ZKVMAddr: "0x00000000000000000000000000000000000000d0", ExtraData: map[string]any{}}, nil
}

func (s *proofCountingStore) GetZKProof(context.Context, uint64) (*thebegateway.ZKProofRecord, error) {
	s.proofReads.Add(1)
	return &thebegateway.ZKProofRecord{BlockNumber: 7, ProofHash: "0x" + "f7f7f7f7f7f7f7f7f7f7f7f7f7f7f7f7f7f7f7f7f7f7f7f7f7f7f7f7f7f7f7f7",
		StarkProof: make([]byte, 4096)}, nil
}

func (s *proofCountingStore) GetTransactionsByBlock(_ context.Context, n uint64) ([]*thebegateway.TransactionRecord, error) {
	to := "0x00000000000000000000000000000000000000bb"
	var out []*thebegateway.TransactionRecord
	for i, h := range []string{"0x" + "a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0", "0x" + "a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1"} {
		out = append(out, &thebegateway.TransactionRecord{TxHash: h, BlockNumber: n, TxIndex: int16(i),
			FromAddr: "0x00000000000000000000000000000000000000aa", ToAddr: &to, ValueWei: "1", Nonce: "0",
			Type: int16(i * 2), GasLimit: "21000", GasPriceWei: "35000000000"})
	}
	return out, nil
}

func (s *proofCountingStore) GetL1FinalityForBlock(context.Context, uint64) (*thebegateway.L1FinalityRecord, error) {
	return &thebegateway.L1FinalityRecord{Confirmation: "0x" + "e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1", L1BlockNumber: 9}, nil
}

func (s *proofCountingStore) GetContractReceipt(context.Context, string) (*store.ContractReceipt, error) {
	return &store.ContractReceipt{Found: false}, nil
}

// WebSocket newHeads builds each block without reading its ZK proof, and the
// block is the one the full read (proof included) gives.
func TestGetBlockForSubscription_ReadsNoProof(t *testing.T) {
	s := &proofCountingStore{}
	DB_OPs.SetGlobalHandle(s)
	t.Cleanup(func() { DB_OPs.SetGlobalHandle(nil) })

	full, err := DB_OPs.GetZKBlockByNumber(nil, 7)
	if err != nil {
		t.Fatal(err)
	}
	want, err := Utils.ConvertZKBlockToBlock(full)
	if err != nil {
		t.Fatal(err)
	}

	s.proofReads.Store(0)
	got, err := getBlockForSubscription(context.Background(), 7)
	if err != nil {
		t.Fatal(err)
	}
	if r := s.proofReads.Load(); r != 0 {
		t.Fatalf("%d proof reads, want 0", r)
	}
	if len(got.Transactions) != 2 || !reflect.DeepEqual(got, want) {
		t.Fatalf("newHeads block differs from the full read's:\n got: %+v\nwant: %+v", got, want)
	}
}
