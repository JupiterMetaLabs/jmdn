package DB_OPs

// Crash-safe commit of one contract transaction.
//
// A contract transaction changes two stores: contract state (code, storage and
// nonces, in the KV) and account documents (SQL). No single commit covers both,
// so ApplyContractTx first saves one durable record of everything the
// transaction will write, as absolute values, and only then writes it. From the
// moment the record is on disk the transaction always completes: whoever finds
// the record (boot recovery, or the next block apply in this process) writes the
// recorded values again and never executes the contract a second time.
//
//	save record → list block (BlockCommittedContractState) → contract state → account documents → tx marker →
//	event logs, receipt → clear record
//
// The record is never dropped to undo the transaction. Contract state has no
// undo, so once its first key may be written the only way back to a consistent
// state is forward.
//
// STORAGE: one record at a time, under fixed keys that every transaction
// overwrites and that are emptied on success. It does not grow with the chain.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	ethtypes "github.com/ethereum/go-ethereum/core/types"

	"gossipnode/DB_OPs/thebegateway"
)

const (
	// txApplyRecordVersion marks the record form that carries contract state.
	// Such a record keeps the older form's fields empty, so a binary that
	// predates it rejects the record as malformed and refuses to start. It must
	// not read it and write the accounts without the contract state.
	txApplyRecordVersion = 2

	// txApplyPartKeyPrefix keys the parts of a record too large for one value.
	txApplyPartKeyPrefix = "tx_apply_redo_part:"

	// contractStateKeyPrefix is the only key space a record may write to.
	contractStateKeyPrefix = "contract:"
)

// txApplyPartSize is the most record bytes stored under one key. It stays below
// Badger's 1 MiB value threshold (larger values go to value-log files, which
// need a separate garbage collection) and far below its transaction size limit.
// A variable for tests.
var txApplyPartSize = 512 << 10

// ErrContractApplyPending marks a contract transaction whose record is saved but
// whose writes are not all confirmed. It must be neither rolled back nor executed
// again while the record exists. CompletePendingContractApply, or boot recovery,
// finishes it; applying its block again then skips it. (If the store failed both
// the record's write and its erasure, the record is assumed saved. Should it not
// be there after all, nothing was applied and the block's next apply executes the
// transaction normally.)
var ErrContractApplyPending = errors.New("contract transaction recorded but not fully written; it is completed from its record")

// ContractStateOp is one absolute contract-state write: the store key and its
// new value (empty is the store's tombstone).
type ContractStateOp struct {
	Key   []byte `json:"k"`
	Value []byte `json:"v"`
}

// ContractTxApply is everything one contract transaction writes.
type ContractTxApply struct {
	TxHash    string `json:"tx_hash"`
	AppliedAt int64  `json:"applied_at"`
	// The block the transaction belongs to, to identify a pending record in
	// logs and errors. Completing a record does not depend on it.
	BlockNumber uint64 `json:"block_number"`
	BlockHash   string `json:"block_hash"`
	// Success: the transaction did not revert, so its block cannot be rolled
	// back any more (BlockCommittedContractState).
	Success bool `json:"success,omitempty"`

	State []ContractStateOp `json:"state,omitempty"`
	Docs  []*Account        `json:"docs"`
	// Logs and Receipt are derived indexes: a failure to write them never fails
	// the transaction. They are recorded because a recovered transaction is not
	// executed again, so nothing else could produce them.
	Logs    []*ethtypes.Log                     `json:"logs,omitempty"`
	Receipt *thebegateway.ContractReceiptRecord `json:"receipt,omitempty"`
}

func (a *ContractTxApply) validate() error {
	if a.TxHash == "" {
		return errors.New("empty tx hash")
	}
	if len(a.Docs) == 0 {
		return errors.New("no account docs staged")
	}
	for _, d := range a.Docs {
		if d == nil {
			return errors.New("nil account doc")
		}
	}
	for _, op := range a.State {
		if !strings.HasPrefix(string(op.Key), contractStateKeyPrefix) {
			return fmt.Errorf("state key %q is outside %q", op.Key, contractStateKeyPrefix)
		}
	}
	return nil
}

// ContractApplyResult reports the best-effort index writes of an applied
// transaction.
type ContractApplyResult struct {
	LogsErr    error
	ReceiptErr error
}

// contractStateWriter writes staged contract state, in order. Installed at
// startup so DB_OPs does not import DB_OPs/contractDB.
var (
	contractStateWriterMu sync.RWMutex
	contractStateWriter   func([]ContractStateOp) error
)

// SetContractStateWriter installs the contract-state writer. Call it at startup
// before RecoverPendingTxApply, whether or not contract execution is enabled: a
// record left by an earlier run may need it. nil uninstalls it.
func SetContractStateWriter(fn func([]ContractStateOp) error) {
	contractStateWriterMu.Lock()
	contractStateWriter = fn
	contractStateWriterMu.Unlock()
}

// ContractStateWriterFor returns a writer over a store's put function.
func ContractStateWriterFor(put func(key, value []byte) error) func([]ContractStateOp) error {
	return func(ops []ContractStateOp) error {
		for i, op := range ops {
			value := op.Value
			if value == nil {
				value = []byte{} // tombstone: written, never skipped
			}
			if err := put(op.Key, value); err != nil {
				return fmt.Errorf("%s (%d/%d written): %w", op.Key, i, len(ops), err)
			}
		}
		return nil
	}
}

func writeContractState(ops []ContractStateOp) error {
	if len(ops) == 0 {
		return nil
	}
	contractStateWriterMu.RLock()
	write := contractStateWriter
	contractStateWriterMu.RUnlock()
	if write == nil {
		return errors.New("no contract state writer installed (SetContractStateWriter)")
	}
	return write(ops)
}

// txApplyHeader is what a version-2 record stores under txApplyRedoKey. The
// body is inline, or split over Parts part keys that are written first. The
// header is written last, so its write alone makes the record exist, and the
// digest binds it to exactly the parts it was written with.
type txApplyHeader struct {
	Version  int             `json:"version"`
	Contract string          `json:"contract_tx"`
	Block    uint64          `json:"block_number"`
	Hash     string          `json:"block_hash"`
	Body     json.RawMessage `json:"body,omitempty"`
	Parts    int             `json:"parts,omitempty"`
	SHA256   string          `json:"sha256,omitempty"`
}

func txApplyPartKey(i int) string { return fmt.Sprintf("%s%d", txApplyPartKeyPrefix, i) }

// saveContractRecord makes the record durable. On an error saved says whether
// the record may nevertheless be on disk.
func saveContractRecord(h redoStore, a *ContractTxApply) (saved bool, err error) {
	body, err := json.Marshal(a)
	if err != nil {
		return false, fmt.Errorf("encode record: %w", err)
	}
	hdr := txApplyHeader{Version: txApplyRecordVersion, Contract: a.TxHash, Block: a.BlockNumber, Hash: a.BlockHash}
	if len(body) <= txApplyPartSize {
		hdr.Body = body
	} else {
		sum := sha256.Sum256(body)
		hdr.SHA256 = hex.EncodeToString(sum[:])
		for rest := body; len(rest) > 0; hdr.Parts++ {
			n := min(len(rest), txApplyPartSize)
			if err := h.PutSyncKV(txApplyPartKey(hdr.Parts), rest[:n]); err != nil {
				return false, fmt.Errorf("write record part %d: %w", hdr.Parts, err)
			}
			rest = rest[n:]
		}
	}
	raw, err := json.Marshal(hdr)
	if err != nil {
		return false, fmt.Errorf("encode record header: %w", err)
	}
	if err := h.PutSyncKV(txApplyRedoKey, raw); err != nil {
		// A failed write can still have reached the disk. Nothing is applied
		// yet, so erasing it returns to "nothing happened"; if that fails too,
		// the record must be assumed present.
		if cerr := clearTxApplyRedo(h); cerr != nil {
			return true, fmt.Errorf("write record: %w (and %v)", err, cerr)
		}
		return false, fmt.Errorf("write record: %w", err)
	}
	return true, nil
}

// decodeContractRecord reads a version-2 record. ok is false when raw is the
// older form, which the caller decodes.
func decodeContractRecord(h redoStore, raw []byte) (a *ContractTxApply, hdr txApplyHeader, ok bool, err error) {
	if err := json.Unmarshal(raw, &hdr); err != nil {
		return nil, hdr, false, fmt.Errorf("decode apply redo: %w", err)
	}
	if hdr.Version == 0 {
		return nil, hdr, false, nil
	}
	if hdr.Version != txApplyRecordVersion {
		return nil, hdr, true, fmt.Errorf("apply redo record has version %d, this binary supports %d", hdr.Version, txApplyRecordVersion)
	}
	body := []byte(hdr.Body)
	if hdr.Parts > 0 {
		body = nil
		for i := 0; i < hdr.Parts; i++ {
			part, err := h.GetSyncKV(txApplyPartKey(i))
			if err != nil {
				return nil, hdr, true, fmt.Errorf("read apply redo part %d: %w", i, err)
			}
			body = append(body, part...)
		}
		if sum := sha256.Sum256(body); hex.EncodeToString(sum[:]) != hdr.SHA256 {
			return nil, hdr, true, fmt.Errorf("apply redo record of tx %s does not match its digest", hdr.Contract)
		}
	}
	a = &ContractTxApply{}
	if err := json.Unmarshal(body, a); err != nil {
		return nil, hdr, true, fmt.Errorf("decode apply redo body: %w", err)
	}
	if err := a.validate(); err != nil {
		return nil, hdr, true, fmt.Errorf("apply redo record is malformed: %w", err)
	}
	return a, hdr, true, nil
}

// clearContractRecord ends the record. The header goes first: without it the
// parts mean nothing, and emptying them only frees their space, so a failure
// there is not one.
func clearContractRecord(h redoStore, parts int) error {
	if err := clearTxApplyRedo(h); err != nil {
		return err
	}
	for i := 0; i < parts; i++ {
		_ = h.PutSyncKV(txApplyPartKey(i), []byte{})
	}
	return nil
}

// writeContractTx performs the recorded writes. Every one is absolute, so
// running it again after any interruption gives the same state.
func writeContractTx(h redoStore, a *ContractTxApply) (ContractApplyResult, error) {
	var res ContractApplyResult
	if a.Success {
		if err := noteContractStateBlock(h, a.BlockHash); err != nil {
			return res, err
		}
	}
	if err := writeContractState(a.State); err != nil {
		return res, fmt.Errorf("contract state: %w", err)
	}
	if err := writeTxEffects(h, a.Docs, []string{a.TxHash}, a.AppliedAt); err != nil {
		return res, err
	}
	if len(a.Logs) > 0 {
		res.LogsErr = GlobalLogWriter.Write(a.Logs)
	}
	if a.Receipt != nil {
		res.ReceiptErr = WriteContractReceipt(nil, a.Receipt)
	}
	return res, nil
}

// ApplyContractTx commits one contract transaction's complete effect.
//
// An error wrapping ErrContractApplyPending means a record is saved, this
// transaction's or an earlier one's that is still unresolved: it will be
// completed, and the caller must not roll back. Any other error means nothing
// was written.
//
// Caller must hold LockStateApply.
func ApplyContractTx(a *ContractTxApply) (ContractApplyResult, error) {
	var none ContractApplyResult
	if err := a.validate(); err != nil {
		return none, fmt.Errorf("ApplyContractTx %s: %w", a.TxHash, err)
	}
	h, err := getHandle(nil)
	if err != nil {
		return none, fmt.Errorf("ApplyContractTx %s: %w", a.TxHash, err)
	}
	if err := refuseIfApplyPending(h); err != nil {
		return none, fmt.Errorf("ApplyContractTx %s: %w", a.TxHash, err)
	}
	if saved, err := saveContractRecord(h, a); err != nil {
		if saved {
			return none, fmt.Errorf("ApplyContractTx %s: %w: %w", a.TxHash, ErrContractApplyPending, err)
		}
		return none, fmt.Errorf("ApplyContractTx %s: %w", a.TxHash, err)
	}
	res, err := completeContractRecord(h)
	if err != nil {
		return res, fmt.Errorf("ApplyContractTx %s: %w: %w", a.TxHash, ErrContractApplyPending, err)
	}
	return res, nil
}

// completeContractRecord writes what the saved record holds and clears it. The
// live path uses it too, so what it writes is always what a recovery would.
func completeContractRecord(h redoStore) (ContractApplyResult, error) {
	var none ContractApplyResult
	raw, err := h.GetSyncKV(txApplyRedoKey)
	if err != nil {
		return none, fmt.Errorf("read apply redo: %w", err)
	}
	a, hdr, ok, err := decodeContractRecord(h, raw)
	if err != nil {
		return none, err
	}
	if !ok {
		return none, errors.New("no contract record to complete")
	}
	res, err := writeContractTx(h, a)
	if err != nil {
		return res, err
	}
	return res, clearContractRecord(h, hdr.Parts)
}

// pendingContractTx returns the header of the contract transaction record that is
// waiting, nil when there is none (or the pending record is the older,
// account-only form). It does not read the body.
func pendingContractTx(h redoStore) (*txApplyHeader, error) {
	raw, err := h.GetSyncKV(txApplyRedoKey)
	if err != nil {
		return nil, fmt.Errorf("read apply redo: %w", err)
	}
	if len(raw) == 0 {
		return nil, nil
	}
	var hdr txApplyHeader
	if err := json.Unmarshal(raw, &hdr); err != nil {
		return nil, fmt.Errorf("decode apply redo: %w", err)
	}
	if hdr.Version == 0 {
		return nil, nil
	}
	return &hdr, nil
}

// label names the recorded transaction and its own block, which is not always
// the block whose apply reports it.
func (hdr *txApplyHeader) label() string {
	return fmt.Sprintf("tx %s of block %d (%s)", hdr.Contract, hdr.Block, hdr.Hash)
}

// CompletePendingContractApply finishes a contract transaction whose writes
// failed earlier in this process, and returns its hash ("" when none was
// pending). Run it before reading any state a block or a reconciliation builds
// on. On an error nothing may be applied: the state is still partial.
//
// Caller must hold LockStateApply.
func CompletePendingContractApply() (string, error) {
	h, err := getHandle(nil)
	if err != nil {
		return "", fmt.Errorf("complete contract apply: %w", err)
	}
	pending, err := pendingContractTx(h)
	if err != nil {
		return "", fmt.Errorf("complete contract apply: %w", err)
	}
	if pending == nil {
		return "", nil
	}
	if _, err := completeContractRecord(h); err != nil {
		return "", fmt.Errorf("complete contract apply of %s: %w: %w", pending.label(), ErrContractApplyPending, err)
	}
	return pending.Contract, nil
}

// contractStateBlocksKey holds the hashes of the latest blocks that committed
// contract state, newest first. Contract state has no undo, so a block listed
// here must never be rolled back, also when a later attempt at it, in this
// process or after a restart, skips the transaction that committed it. An entry
// stays true, so none is removed; the list is short because only blocks still
// being applied are ever looked up.
const contractStateBlocksKey = "contract_state_blocks"

const contractStateBlocksKept = 16

func contractStateBlocks(h redoStore) ([]string, error) {
	raw, err := h.GetSyncKV(contractStateBlocksKey)
	if err != nil {
		return nil, fmt.Errorf("read contract-state blocks: %w", err)
	}
	if len(raw) == 0 {
		return nil, nil
	}
	var blocks []string
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return nil, fmt.Errorf("decode contract-state blocks: %w", err)
	}
	return blocks, nil
}

// noteContractStateBlock lists the block. It is part of writing a recorded
// transaction, so a recovery repeats it.
func noteContractStateBlock(h redoStore, blockHash string) error {
	blocks, err := contractStateBlocks(h)
	if err != nil {
		return err
	}
	if slices.Contains(blocks, blockHash) {
		return nil
	}
	blocks = append([]string{blockHash}, blocks...)
	raw, err := json.Marshal(blocks[:min(len(blocks), contractStateBlocksKept)])
	if err != nil {
		return fmt.Errorf("encode contract-state blocks: %w", err)
	}
	if err := h.PutSyncKV(contractStateBlocksKey, raw); err != nil {
		return fmt.Errorf("write contract-state blocks: %w", err)
	}
	return nil
}

// BlockCommittedContractState reports whether a contract transaction of the block
// that did not revert is applied on this store.
func BlockCommittedContractState(blockHash string) (bool, error) {
	h, err := getHandle(nil)
	if err != nil {
		return false, fmt.Errorf("contract-state blocks: %w", err)
	}
	blocks, err := contractStateBlocks(h)
	return slices.Contains(blocks, blockHash), err
}
