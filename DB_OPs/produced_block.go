package DB_OPs

// The producer's record of the certified block it is applying.
//
// The producer applies a block before any peer has it, and withholds a block it
// could not store. If the process dies in between, its state holds part of a
// block that nobody will ever send it: a block proposed on top of that carries a
// state fingerprint no other node has. So the whole certified block is saved
// before its first write, and boot finishes that same block
// (messaging.ResumeProducedBlock).
//
//	save record → apply → store → advance tip → clear record
//
// STORAGE: one block at a time, under fixed keys the next block overwrites, in
// the same store as the state it describes: a rebuild wipes both. It does not
// grow with the chain.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/ethereum/go-ethereum/common"

	"gossipnode/config"
)

const (
	producedBlockKey        = "produced_block"
	producedBlockPartPrefix = "produced_block_part:"
	producedBlockVersion    = 1
)

// producedBlockHeader is stored under producedBlockKey, after every part, so its
// write alone makes the record exist. An empty value means there is no record.
type producedBlockHeader struct {
	Version int         `json:"version"`
	Number  uint64      `json:"block_number"`
	Hash    common.Hash `json:"block_hash"`
	// The parts, joined: the block's JSON without its proof, then the raw proof
	// (megabytes, which JSON would make a third larger).
	Parts   int    `json:"parts"`
	JSONLen int    `json:"json_len"`
	SHA256  string `json:"sha256"`
	// AlreadyApplied lists the block's transactions that carried an applied
	// marker before this block was applied. They say nothing about whether the
	// state holds this block.
	AlreadyApplied []string `json:"already_applied,omitempty"`
	// RollingBack is set before a rollback of the block revokes its first
	// marker. The markers no longer tell what the state holds from there on.
	RollingBack bool `json:"rolling_back,omitempty"`
	// Unapplied is set when the state is known to hold nothing of the block (its
	// rollback completed) but the record could not be cleared. The next start
	// drops such a record.
	Unapplied bool `json:"unapplied,omitempty"`
}

// ProducedBlock identifies a recorded block. Load reads the block itself.
type ProducedBlock struct {
	Number      uint64
	Hash        common.Hash
	RollingBack bool
	Unapplied   bool
}

func producedBlockPartKey(i int) string { return fmt.Sprintf("%s%d", producedBlockPartPrefix, i) }

func readProducedBlockHeader(h redoStore) (*producedBlockHeader, error) {
	raw, err := h.GetSyncKV(producedBlockKey)
	if err != nil {
		return nil, fmt.Errorf("read produced-block record: %w", err)
	}
	if len(raw) == 0 {
		return nil, nil
	}
	var hdr producedBlockHeader
	if err := json.Unmarshal(raw, &hdr); err != nil {
		return nil, fmt.Errorf("decode produced-block record: %w", err)
	}
	if hdr.Version != producedBlockVersion {
		return nil, fmt.Errorf("produced-block record has version %d, this binary supports %d", hdr.Version, producedBlockVersion)
	}
	return &hdr, nil
}

func writeProducedBlockHeader(h redoStore, hdr *producedBlockHeader) error {
	raw, err := json.Marshal(hdr)
	if err != nil {
		return fmt.Errorf("encode produced-block record: %w", err)
	}
	if err := h.PutSyncKV(producedBlockKey, raw); err != nil {
		return fmt.Errorf("write produced-block record: %w", err)
	}
	return nil
}

// SaveProducedBlock makes block's record durable. Call it before the block's
// first write; on an error the block must not be applied. It refuses to replace
// the record of another block.
func SaveProducedBlock(block *config.ZKBlock) error {
	h, err := getHandle(nil)
	if err != nil {
		return fmt.Errorf("save produced block: %w", err)
	}
	old, err := readProducedBlockHeader(h)
	if err != nil {
		return err
	}
	if old != nil {
		return fmt.Errorf("save produced block %d: block %d (%s) is still recorded", block.BlockNumber, old.Number, old.Hash.Hex())
	}

	applied, err := FilterProcessedTxMarkers(blockTxHashes(block))
	if err != nil {
		return fmt.Errorf("save produced block: %w", err)
	}
	hdr := &producedBlockHeader{Version: producedBlockVersion, Number: block.BlockNumber, Hash: block.BlockHash}
	for hash := range applied {
		hdr.AlreadyApplied = append(hdr.AlreadyApplied, hash)
	}

	noProof := *block
	if len(block.StarkProof) > 0 {
		noProof.StarkProof = nil
	}
	body, err := json.Marshal(&noProof)
	if err != nil {
		return fmt.Errorf("encode produced block: %w", err)
	}
	hdr.JSONLen = len(body)
	body = append(body, block.StarkProof...)
	sum := sha256.Sum256(body)
	hdr.SHA256 = hex.EncodeToString(sum[:])
	for rest := body; len(rest) > 0; hdr.Parts++ {
		n := min(len(rest), txApplyPartSize)
		if err := h.PutSyncKV(producedBlockPartKey(hdr.Parts), rest[:n]); err != nil {
			return fmt.Errorf("write produced block part %d: %w", hdr.Parts, err)
		}
		rest = rest[n:]
	}
	if err := writeProducedBlockHeader(h, hdr); err != nil {
		// The failed write can still have reached the disk. Nothing is applied
		// yet, so a record that stays is dropped later: its block is not in the
		// state.
		if cerr := ClearProducedBlock(); cerr != nil {
			return fmt.Errorf("%w (and %w)", err, cerr)
		}
		return err
	}
	return nil
}

// RecordedProducedBlock returns the recorded block's identity, nil when there is
// no record.
func RecordedProducedBlock() (*ProducedBlock, error) {
	h, err := getHandle(nil)
	if err != nil {
		return nil, fmt.Errorf("produced-block record: %w", err)
	}
	hdr, err := readProducedBlockHeader(h)
	if err != nil || hdr == nil {
		return nil, err
	}
	return &ProducedBlock{Number: hdr.Number, Hash: hdr.Hash, RollingBack: hdr.RollingBack, Unapplied: hdr.Unapplied}, nil
}

// MarkProducedBlockUnapplied notes that the state holds nothing of the recorded
// block blockHash, for when the record cannot be cleared. One write, like the
// clear it stands in for. Nothing is written when another block is recorded.
func MarkProducedBlockUnapplied(blockHash common.Hash) error {
	h, err := getHandle(nil)
	if err != nil {
		return fmt.Errorf("mark produced block unapplied: %w", err)
	}
	hdr, err := readProducedBlockHeader(h)
	if err != nil {
		return fmt.Errorf("mark produced block unapplied: %w", err)
	}
	if hdr == nil || hdr.Hash != blockHash || hdr.Unapplied {
		return nil
	}
	hdr.Unapplied = true
	if err := writeProducedBlockHeader(h, hdr); err != nil {
		return fmt.Errorf("mark produced block unapplied: %w", err)
	}
	return nil
}

// LoadProducedBlock reads the recorded block. There must be one.
func LoadProducedBlock() (*config.ZKBlock, error) {
	h, err := getHandle(nil)
	if err != nil {
		return nil, fmt.Errorf("load produced block: %w", err)
	}
	hdr, err := readProducedBlockHeader(h)
	if err != nil {
		return nil, err
	}
	if hdr == nil {
		return nil, errors.New("load produced block: no block is recorded")
	}
	var body []byte
	for i := 0; i < hdr.Parts; i++ {
		part, err := h.GetSyncKV(producedBlockPartKey(i))
		if err != nil {
			return nil, fmt.Errorf("read produced block part %d: %w", i, err)
		}
		body = append(body, part...)
	}
	if sum := sha256.Sum256(body); hex.EncodeToString(sum[:]) != hdr.SHA256 || hdr.JSONLen > len(body) {
		return nil, fmt.Errorf("recorded block %d (%s) does not match its digest", hdr.Number, hdr.Hash.Hex())
	}
	block := &config.ZKBlock{}
	if err := json.Unmarshal(body[:hdr.JSONLen], block); err != nil {
		return nil, fmt.Errorf("decode produced block: %w", err)
	}
	if proof := body[hdr.JSONLen:]; len(proof) > 0 {
		block.StarkProof = proof
	}
	if block.BlockNumber != hdr.Number || block.BlockHash != hdr.Hash {
		return nil, fmt.Errorf("recorded block %d (%s) holds block %d (%s)", hdr.Number, hdr.Hash.Hex(), block.BlockNumber, block.BlockHash.Hex())
	}
	return block, nil
}

// ProducedBlockInState reports whether the state holds any transaction that the
// recorded block, block, applied. A block whose rollback completed holds none.
func ProducedBlockInState(block *config.ZKBlock) (bool, error) {
	h, err := getHandle(nil)
	if err != nil {
		return false, fmt.Errorf("produced block in state: %w", err)
	}
	hdr, err := readProducedBlockHeader(h)
	if err != nil {
		return false, err
	}
	if hdr == nil || hdr.Hash != block.BlockHash {
		return false, fmt.Errorf("produced block in state: block %d (%s) is not the recorded one", block.BlockNumber, block.BlockHash.Hex())
	}
	applied, err := FilterProcessedTxMarkers(blockTxHashes(block))
	if err != nil {
		return false, fmt.Errorf("produced block in state: %w", err)
	}
	for _, hash := range hdr.AlreadyApplied {
		delete(applied, hash)
	}
	return len(applied) > 0, nil
}

// ClearProducedBlock ends the record. The parts stay until the next block
// overwrites them; without the header they mean nothing.
func ClearProducedBlock() error {
	h, err := getHandle(nil)
	if err != nil {
		return fmt.Errorf("clear produced block: %w", err)
	}
	if err := h.PutSyncKV(producedBlockKey, []byte{}); err != nil {
		return fmt.Errorf("clear produced block: %w", err)
	}
	return nil
}

// BeginBlockRollback prepares the store for undoing a block. Call it before
// revoking any of the block's markers or restoring a balance; on an error the
// rollback must not run. It completes a contract transaction another block left
// recorded, drops the pending apply record (DiscardPendingTxApply) and, when the
// block is the recorded produced one, notes that its rollback started: a death
// part-way through leaves revoked markers over balances that are not all
// restored, which boot must not take for "nothing was applied".
//
// Caller must hold LockStateApply.
func BeginBlockRollback(blockHash common.Hash) error {
	h, err := getHandle(nil)
	if err != nil {
		return fmt.Errorf("begin rollback: %w", err)
	}
	if err := completeOtherBlockContractTx(h, blockHash); err != nil {
		return err
	}
	if err := DiscardPendingTxApply(); err != nil {
		return err
	}
	hdr, err := readProducedBlockHeader(h)
	if err != nil {
		return fmt.Errorf("begin rollback: %w", err)
	}
	if hdr == nil || hdr.Hash != blockHash || hdr.RollingBack {
		return nil
	}
	hdr.RollingBack = true
	if err := writeProducedBlockHeader(h, hdr); err != nil {
		return fmt.Errorf("begin rollback: %w", err)
	}
	return nil
}

// completeOtherBlockContractTx completes a contract transaction that a block
// other than blockHash left recorded. Blocks with different hashes apply in
// parallel, so another block's write can fail while this one is being applied.
// That record must not stop this block's rollback, and completing it is what the
// other block's next attempt would do. A record of this block itself is left
// alone: completing it would write a marker this rollback does not revoke, and
// DiscardPendingTxApply refuses it.
//
// Caller must hold LockStateApply.
func completeOtherBlockContractTx(h redoStore, blockHash common.Hash) error {
	pending, err := pendingContractTx(h)
	if err != nil {
		return fmt.Errorf("begin rollback: %w", err)
	}
	if pending == nil || strings.EqualFold(pending.Hash, blockHash.Hex()) {
		return nil
	}
	if _, err := CompletePendingContractApply(); err != nil {
		return fmt.Errorf("begin rollback: %w", err)
	}
	return nil
}

func blockTxHashes(block *config.ZKBlock) []string {
	hashes := make([]string, len(block.Transactions))
	for i := range block.Transactions {
		hashes[i] = block.Transactions[i].Hash.String()
	}
	return hashes
}
