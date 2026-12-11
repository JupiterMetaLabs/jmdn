package gETH

import (
	"context"
	"encoding/hex"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gossipnode/DB_OPs"
	"gossipnode/DB_OPs/store"
	"gossipnode/DB_OPs/thebegateway"
	"gossipnode/gETH/proto"

	gproto "google.golang.org/protobuf/proto"
)

const (
	grpcTestBlockHash = "0x" + "c7c7c7c7c7c7c7c7c7c7c7c7c7c7c7c7c7c7c7c7c7c7c7c7c7c7c7c7c7c7c7c7"
	grpcTestTxHash    = "0x" + "a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0"
)

// grpcBlockStore holds one block (7) with one transaction and a proof, and
// counts proof reads. Other handle methods panic (nil embedded interface).
type grpcBlockStore struct {
	store.ThebeHandle
	proofReads atomic.Int64
}

func (s *grpcBlockStore) record() *thebegateway.BlockRecord {
	return &thebegateway.BlockRecord{BlockNumber: 7, BlockHash: grpcTestBlockHash,
		ParentHash: "0x" + strings.Repeat("c6", 32), TxsRoot: "0x" + strings.Repeat("77", 32),
		StateRoot: "0x" + strings.Repeat("55", 32), Timestamp: time.Unix(1_765_000_007, 0).UTC(),
		CoinbaseAddr: "0x00000000000000000000000000000000000000c0", GasLimit: 30_000_000, GasUsed: 21_000,
		Status: 1, ExtraData: map[string]any{}}
}

func (s *grpcBlockStore) GetBlock(_ context.Context, n uint64) (*thebegateway.BlockRecord, error) {
	if n != 7 {
		return nil, errors.New("sql: no rows in result set")
	}
	return s.record(), nil
}

func (s *grpcBlockStore) GetBlockByHash(_ context.Context, h string) (*thebegateway.BlockRecord, error) {
	if strings.TrimPrefix(h, "0x") != strings.TrimPrefix(grpcTestBlockHash, "0x") {
		return nil, errors.New("sql: no rows in result set")
	}
	return s.record(), nil
}

func (s *grpcBlockStore) GetZKProof(context.Context, uint64) (*thebegateway.ZKProofRecord, error) {
	s.proofReads.Add(1)
	return &thebegateway.ZKProofRecord{BlockNumber: 7, ProofHash: "0x" + strings.Repeat("f7", 32), StarkProof: make([]byte, 4096)}, nil
}

func (s *grpcBlockStore) GetTransactionsByBlock(context.Context, uint64) ([]*thebegateway.TransactionRecord, error) {
	to := "0x00000000000000000000000000000000000000bb"
	return []*thebegateway.TransactionRecord{{TxHash: grpcTestTxHash, BlockNumber: 7,
		FromAddr: "0x00000000000000000000000000000000000000aa", ToAddr: &to, ValueWei: "1", Nonce: "0",
		GasLimit: "21000", GasPriceWei: "35000000000"}}, nil
}

func (s *grpcBlockStore) GetL1FinalityForBlock(context.Context, uint64) (*thebegateway.L1FinalityRecord, error) {
	return nil, errors.New("sql: no rows in result set")
}

// gRPC GetBlockByNumber / GetBlockByHash (and GetReceiptByHash, which reads
// through GetBlockByHash) build their response without reading the ZK proof,
// and the response is the one built from the full reads.
func TestGRPCBlockReads_ReadNoProof(t *testing.T) {
	s := &grpcBlockStore{}
	DB_OPs.SetGlobalHandle(s)
	t.Cleanup(func() { DB_OPs.SetGlobalHandle(nil) })

	fullByNum, err := DB_OPs.GetZKBlockByNumber(nil, 7)
	if err != nil {
		t.Fatal(err)
	}
	wantByNum, err := ConvertZKBlockToETHBlock(fullByNum)
	if err != nil {
		t.Fatal(err)
	}
	fullByHash, err := DB_OPs.GetZKBlockByHash(nil, strings.TrimPrefix(grpcTestBlockHash, "0x"))
	if err != nil {
		t.Fatal(err)
	}
	wantByHash, err := ConvertZKBlockToETHBlock(fullByHash)
	if err != nil {
		t.Fatal(err)
	}

	s.proofReads.Store(0)
	gotByNum, err := _GetBlockByNumber(context.Background(), &proto.GetBlockByNumberReq{Number: 7})
	if err != nil {
		t.Fatal(err)
	}
	hashBytes, _ := hex.DecodeString(strings.TrimPrefix(grpcTestBlockHash, "0x"))
	gotByHash, err := _GetBlockByHash(context.Background(), &proto.GetBlockByHashReq{Hash: hashBytes})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := _GetReceiptByHash(context.Background(), &proto.GetByHashReq{Hash: hashBytes}); err != nil {
		t.Fatal(err)
	}
	if r := s.proofReads.Load(); r != 0 {
		t.Fatalf("%d proof reads, want 0", r)
	}
	if len(gotByNum.Transactions) != 1 || !gproto.Equal(gotByNum, wantByNum) {
		t.Fatalf("GetBlockByNumber differs from the full read's:\n got: %v\nwant: %v", gotByNum, wantByNum)
	}
	if !gproto.Equal(gotByHash, wantByHash) {
		t.Fatalf("GetBlockByHash differs from the full read's:\n got: %v\nwant: %v", gotByHash, wantByHash)
	}
}
