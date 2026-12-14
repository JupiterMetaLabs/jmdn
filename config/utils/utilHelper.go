package utils

import (
	"fmt"

	"gossipnode/config"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/trie"
)

//
// -------- Big Int <-> String --------
//

//
// -------- Uint64 <-> String --------
//

//
// -------- Bytes <-> String (hex/base64/utf8) --------
//

//
// -------- Address/DID helpers --------
//

// GenerateReceiptRoot returns a block's receipts root the way Ethereum computes
// it: the root of the Merkle-Patricia trie keyed by RLP(index), each value the
// consensus encoding of that receipt (types.Receipts.EncodeIndex: type byte
// for a typed receipt, then RLP of status, cumulative gas used, logs bloom and
// logs). An empty list gives types.EmptyReceiptsHash
// (0x56e81f17...b421).
//
// Each receipt is built from exactly the values eth_getTransactionReceipt
// returns for it (type, status, cumulativeGasUsed, logsBloom, and each log's
// address, topics and data), so a client can recompute the root from those
// responses with go-ethereum, ethers, viem or similar and compare it with the
// block's receiptsRoot. The logs bloom is JMDN's own (GenerateLogsBloom), not
// go-ethereum's types.CreateBloom, so recompute the root with the logsBloom
// each receipt response carries, not a bloom derived from its logs.
//
// The receipts root is a read-time RPC value only: it is not part of the
// block hash, the consensus hash or the state fingerprint, and no stored or
// gossiped block carries it.
//
// Receipt types outside go-ethereum's supported set (0-4) are encoded by
// EncodeIndex as the type byte alone; JMDN stores types 0, 1 and 2.
func GenerateReceiptRoot(receipts []*config.Receipt) ([]byte, error) {
	list := make(types.Receipts, 0, len(receipts))
	for i, r := range receipts {
		if r == nil {
			return nil, fmt.Errorf("receipt %d is nil", i)
		}
		er, err := ethReceipt(r)
		if err != nil {
			return nil, fmt.Errorf("receipt %d: %w", i, err)
		}
		list = append(list, er)
	}
	root := types.DeriveSha(list, trie.NewStackTrie(nil))
	return root.Bytes(), nil
}

// ethReceipt returns the go-ethereum receipt holding r's consensus fields:
// Type, Status, CumulativeGasUsed, Bloom (r.LogsBloom as returned by the RPC)
// and Logs (address, topics, data). Other fields are not set.
func ethReceipt(r *config.Receipt) (*types.Receipt, error) {
	if len(r.LogsBloom) > types.BloomByteLength {
		return nil, fmt.Errorf("logs bloom is %d bytes, want at most %d", len(r.LogsBloom), types.BloomByteLength)
	}
	logs := make([]*types.Log, len(r.Logs))
	for i := range r.Logs {
		logs[i] = &types.Log{
			Address: r.Logs[i].Address,
			Topics:  r.Logs[i].Topics,
			Data:    r.Logs[i].Data,
		}
	}
	return &types.Receipt{
		Type:              r.Type,
		Status:            r.Status,
		CumulativeGasUsed: r.CumulativeGasUsed,
		Bloom:             types.BytesToBloom(r.LogsBloom),
		Logs:              logs,
	}, nil
}
