package utils

import (
	"bytes"
	"testing"

	"gossipnode/config"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/trie"
)

func TestGenerateReceiptRoot_Empty(t *testing.T) {
	for _, in := range [][]*config.Receipt{nil, {}} {
		got, err := GenerateReceiptRoot(in)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, types.EmptyReceiptsHash.Bytes()) {
			t.Fatalf("empty root %x, want %s", got, types.EmptyReceiptsHash.Hex())
		}
	}
}

// The root is go-ethereum's DeriveSha over receipts with the same consensus
// fields; fields outside the consensus encoding (hashes, indexes, gasUsed,
// contract address, ZK status, log context) do not affect it.
func TestGenerateReceiptRoot_MatchesGoEthereum(t *testing.T) {
	logs := []config.Log{{Address: common.HexToAddress("0xcc"), Topics: []common.Hash{common.HexToHash("0x01")}, Data: []byte{1, 2},
		TxHash: common.HexToHash("0xaa"), LogIndex: 3}}
	in := []*config.Receipt{
		{Type: 0, Status: 1, CumulativeGasUsed: 21_000, LogsBloom: make([]byte, 256), TxHash: common.HexToHash("0x01")},
		{Type: 1, Status: 0, CumulativeGasUsed: 70_000, LogsBloom: GenerateLogsBloom(logs), Logs: logs, GasUsed: 49_000, ZKStatus: "x"},
		{Type: 2, Status: 1, CumulativeGasUsed: 90_000, LogsBloom: make([]byte, 256)},
	}
	got, err := GenerateReceiptRoot(in)
	if err != nil {
		t.Fatal(err)
	}
	want := types.DeriveSha(types.Receipts{
		{Type: 0, Status: 1, CumulativeGasUsed: 21_000, Bloom: types.Bloom{}},
		{Type: 1, Status: 0, CumulativeGasUsed: 70_000, Bloom: types.BytesToBloom(GenerateLogsBloom(logs)),
			Logs: []*types.Log{{Address: logs[0].Address, Topics: logs[0].Topics, Data: logs[0].Data}}},
		{Type: 2, Status: 1, CumulativeGasUsed: 90_000, Bloom: types.Bloom{}},
	}, trie.NewStackTrie(nil))
	if !bytes.Equal(got, want.Bytes()) {
		t.Fatalf("root %x, want %s", got, want.Hex())
	}
	in[0].TxHash, in[1].GasUsed, in[1].ZKStatus, in[1].Logs[0].LogIndex = common.HexToHash("0x02"), 1, "", 9
	if again, _ := GenerateReceiptRoot(in); !bytes.Equal(again, got) {
		t.Fatal("root depends on a field outside the consensus encoding")
	}
}

func TestGenerateReceiptRoot_Errors(t *testing.T) {
	if _, err := GenerateReceiptRoot([]*config.Receipt{nil}); err == nil {
		t.Fatal("nil receipt accepted")
	}
	if _, err := GenerateReceiptRoot([]*config.Receipt{{LogsBloom: make([]byte, 257)}}); err == nil {
		t.Fatal("257-byte bloom accepted")
	}
}
