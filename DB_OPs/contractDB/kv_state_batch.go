package contractDB

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"

	"github.com/ethereum/go-ethereum/common"

	"gossipnode/DB_OPs/cassata"
)

// KVWrite is one staged contract-state write: a store key and its absolute new
// value (kvTombstone for a delete).
type KVWrite struct {
	Key   []byte
	Value []byte
}

// kvBatchOperation holds a single staged write for KVStateBatch: a KV write, or
// fn for a write that goes elsewhere (receipts, to SQL).
type kvBatchOperation struct {
	KVWrite
	fn func() error
}

// KVStateBatch implements StateBatch backed by direct BadgerDB PutDerived writes.
// Hot-state writes (code, storage, nonce, meta) go directly to BadgerDB via PutDerived.
// Receipt writes still go through cassata (SQL-indexed for block/log queries).
type KVStateBatch struct {
	repo *KVStateRepository
	ops  []kvBatchOperation
}

var _ StateBatch = (*KVStateBatch)(nil)

func (b *KVStateBatch) put(key, value []byte) {
	b.ops = append(b.ops, kvBatchOperation{KVWrite: KVWrite{Key: key, Value: value}})
}

// Commit writes the staged operations to BadgerDB in order, one store commit
// each: an error or a crash part-way leaves the earlier ones written.
func (b *KVStateBatch) Commit() error {
	for _, op := range b.ops {
		write := op.fn
		if write == nil {
			write = func() error { return b.repo.kv.PutDerived(op.Key, op.Value) }
		}
		if err := write(); err != nil {
			return fmt.Errorf("KVStateBatch.Commit: %w", err)
		}
	}
	return nil
}

// KVWrites lists the staged writes in order, for a caller that performs them
// itself. It fails if the batch holds a write that is not a KV write.
func (b *KVStateBatch) KVWrites() ([]KVWrite, error) {
	out := make([]KVWrite, 0, len(b.ops))
	for _, op := range b.ops {
		if op.fn != nil {
			return nil, fmt.Errorf("batch holds a write outside the KV store")
		}
		out = append(out, op.KVWrite)
	}
	return out, nil
}

func (b *KVStateBatch) Close() error {
	b.ops = nil
	return nil
}

// ── Write operations (stage for Commit) ──────────────────────────

func (b *KVStateBatch) SaveCode(addr common.Address, code []byte) error {
	key := kvKeyCode(addr)
	val := make([]byte, len(code))
	copy(val, code)
	b.put(key, val)
	return nil
}

func (b *KVStateBatch) DeleteCode(addr common.Address) error {
	key := kvKeyCode(addr)
	b.put(key, kvTombstone)
	return nil
}

func (b *KVStateBatch) SaveStorage(addr common.Address, key common.Hash, value common.Hash) error {
	kvKey := kvKeyStorage(addr, key)
	val := []byte(value.Hex())
	b.put(kvKey, val)
	return nil
}

func (b *KVStateBatch) DeleteStorage(addr common.Address, key common.Hash) error {
	kvKey := kvKeyStorage(addr, key)
	b.put(kvKey, kvTombstone)
	return nil
}

func (b *KVStateBatch) SaveStorageMetadata(addr common.Address, key common.Hash, meta StorageMetadata) error {
	kvKey := kvKeyStorageMeta(addr, key)
	val, err := json.Marshal(meta)
	if err != nil {
		return fmt.Errorf("KVStateBatch.SaveStorageMetadata marshal: %w", err)
	}
	valCopy := make([]byte, len(val))
	copy(valCopy, val)
	b.put(kvKey, valCopy)
	return nil
}

func (b *KVStateBatch) DeleteStorageMetadata(addr common.Address, key common.Hash) error {
	kvKey := kvKeyStorageMeta(addr, key)
	b.put(kvKey, kvTombstone)
	return nil
}

func (b *KVStateBatch) SaveNonce(addr common.Address, nonce uint64) error {
	key := kvKeyNonce(addr)
	val := []byte(strconv.FormatUint(nonce, 10))
	b.put(key, val)
	return nil
}

func (b *KVStateBatch) DeleteNonce(addr common.Address) error {
	key := kvKeyNonce(addr)
	b.put(key, kvTombstone)
	return nil
}

func (b *KVStateBatch) SaveContractMetadata(addr common.Address, data []byte) error {
	key := kvKeyMeta(addr)
	val := make([]byte, len(data))
	copy(val, data)
	b.put(key, val)
	return nil
}

// SaveReceipt writes to SQL via cassata — receipts must be SQL-indexed for
// block-level queries, log filtering, and the contract_receipts table.
func (b *KVStateBatch) SaveReceipt(txHash common.Hash, data []byte) error {
	var receipt TransactionReceipt
	if err := json.Unmarshal(data, &receipt); err != nil {
		receipt = TransactionReceipt{TxHash: txHash}
	}
	r := cassata.ContractReceiptResult{
		TxHash:          txHash.Hex(),
		BlockNumber:     receipt.BlockNumber,
		TxIndex:         receipt.TxIndex,
		Status:          int16(receipt.Status),
		GasUsed:         strconv.FormatUint(receipt.GasUsed, 10),
		ContractAddress: receipt.ContractAddress.Hex(),
		RevertReason:    receipt.RevertReason,
		Raw:             data,
	}
	b.ops = append(b.ops, kvBatchOperation{fn: func() error {
		return b.repo.cas.IngestContractReceipt(context.Background(), r)
	}})
	return nil
}
