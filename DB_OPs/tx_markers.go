// MODULE: DB_OPs/tx_markers
// PURPOSE: Value-aware processed-marker layer + the per-tx apply used by
//          the live executor. ThebeDB retarget of the F4 module.
//
// MARKER SEMANTICS (value-aware, NOT existence-based — unchanged from F4):
//   value > 0  → applied (Unix timestamp of application)
//   value = -1 → REVOKED: the tx's balance effects were rolled back after the
//                marker committed. Rollback overwrites the prefix markers with
//                -1 and every consumer treats -1 as not-processed.
//   unparseable → applied (the lower-risk skip direction; see markerValueApplied).
//
// STORAGE (ThebeDB): markers live in the BadgerDB sync-state KV — the same
// store as the canonical log, so a volume restore rolls markers back together
// with the log that produced the balances (the projection is rebuilt from the
// log). Mode (a) fresh-bootstrap migration: the legacy dual-population
// (defaultdb + accountsdb) dual-read is retired — there is exactly ONE marker
// population.
//
// ORDERING: account writes commit BEFORE their marker (ApplyTxAtomic writes
// docs first, marker last; the drain writes markers strictly after all account
// chunks), so a crash never produces a marker over missing effects.
//
// CRASH SAFETY (live apply): the account writes and the marker are separate
// store commits, so ApplyTxAtomic first persists a redo record holding the
// tx's complete staged post-state (absolute documents, not deltas). If the
// process dies part-way, RecoverPendingTxApply rewrites those same documents
// and the marker at boot — an idempotent roll-forward — instead of letting the
// tx be re-staged from a partially updated base (which would apply it twice).
// A present record is always rolled forward; block rollbacks drop it before
// they revoke markers (see DiscardPendingTxApply). A contract transaction also
// writes contract state; its record and rules are in contract_apply_record.go.

package DB_OPs

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"gossipnode/config"
)

// MarkerRevoked is the value-aware "rolled back" sentinel. Matches the
// convention already used for tx_processing cleanup (Processing.go).
const MarkerRevoked = int64(-1)

// TxProcessedKey / BlockProcessedKey build the marker keys. Formats are frozen —
// they must match the legacy populations already on disk.
func TxProcessedKey(txHash string) string { return "tx_processed:" + txHash }

func TxProcessingKey(txHash string) string      { return "tx_processing:" + txHash }
func BlockProcessedKey(blockHash string) string { return "block_processed:" + blockHash }

// markerValueApplied is the single value-aware decision: does this raw marker
// value mean "applied"? Pure; unit-tested in tx_markers_test.go.
func markerValueApplied(raw []byte) bool {
	v, err := strconv.ParseInt(string(raw), 10, 64)
	if err != nil {
		// Unparseable = APPLIED. All known legacy populations hold JSON int64s
		// (Nov-2025/current defaultdb, Dec-2025 accountsdb), so this branch
		// should be unreachable; if a corrupt value ever lands here,
		// "applied" is the skip direction and the affected tx becomes a case
		// for the historical repair job, which recomputes from the tx index
		// rather than trusting markers.
		return true
	}
	return v != MarkerRevoked
}

// markerKV is the frozen marker wire form: key bytes + decimal-string value
// bytes (identical to toBytes(int64) / the legacy markers on disk). It
// replaces the retired immudb schema.Op with the same GetKv() surface so the
// encoding test pins the exact same bytes.
type markerKV struct {
	Key   []byte
	Value []byte
}

// GetKv preserves the schema.Op accessor shape used by TestMarkerOpEncoding.
func (m *markerKV) GetKv() *markerKV { return m }

// markerOp builds a KV op holding an int64 in the frozen marker encoding
// (JSON int64 = decimal string bytes — matches toBytes and the legacy
// populations on disk).
func markerOp(key string, value int64) *markerKV {
	return &markerKV{
		Key:   []byte(key),
		Value: []byte(strconv.FormatInt(value, 10)),
	}
}

// IsMarkerApplied reads one marker key from the ThebeDB sync-state KV
// (single authoritative population — the legacy defaultdb dual-read retired
// with mode (a) bootstrap).
// Fail direction: (false, err) — callers decide; the live guard sites keep
// their historical fail-open shape (err → process) and log.
func IsMarkerApplied(_ *config.PooledConnection, key string) (bool, error) {
	h, err := getHandle(nil)
	if err != nil {
		return false, fmt.Errorf("marker %s: %w", key, err)
	}
	raw, err := h.GetSyncKV(key)
	if err != nil {
		return false, fmt.Errorf("marker %s: %w", key, err)
	}
	if raw == nil {
		return false, nil
	}
	return markerValueApplied(raw), nil
}

// txApplyRedoKey holds the in-flight live apply. Live applies are serialized by
// LockStateApply, so at most one is ever in flight and a single key suffices.
// An empty value means "nothing pending".
const txApplyRedoKey = "tx_apply_redo"

// txApplyRedo is the persisted form of one in-flight apply. A single-tx apply
// sets TxHash only, in the same format older binaries wrote. A group apply
// (ApplyTxGroupAtomic with more than one tx) sets TxHashes, the full list in
// block order, and leaves TxHash EMPTY: a binary that predates groups rejects
// such a record as malformed and refuses to start, instead of rolling the
// group forward with only one marker.
type txApplyRedo struct {
	TxHash    string     `json:"tx_hash"`
	TxHashes  []string   `json:"tx_hashes,omitempty"`
	AppliedAt int64      `json:"applied_at"`
	Docs      []*Account `json:"docs"`
}

// hashes returns every tx the record covers.
func (r *txApplyRedo) hashes() []string {
	if len(r.TxHashes) > 0 {
		return r.TxHashes
	}
	return []string{r.TxHash}
}

// applyLabel names an apply in errors: the tx hash, or the first hash and a
// count for a group.
func applyLabel(txHashes []string) string {
	switch len(txHashes) {
	case 0:
		return "(no txs)"
	case 1:
		return txHashes[0]
	default:
		return fmt.Sprintf("%s (+%d txs)", txHashes[0], len(txHashes)-1)
	}
}

// redoStore is the subset of the handle the redo record needs.
type redoStore interface {
	GetSyncKV(key string) ([]byte, error)
	PutSyncKV(key string, value []byte) error
}

func readTxApplyRedo(h redoStore) (*txApplyRedo, error) {
	raw, err := h.GetSyncKV(txApplyRedoKey)
	if err != nil {
		return nil, fmt.Errorf("read apply redo: %w", err)
	}
	if len(raw) == 0 {
		return nil, nil
	}
	var r txApplyRedo
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, fmt.Errorf("decode apply redo: %w", err)
	}
	single := r.TxHash != "" && len(r.TxHashes) == 0
	group := r.TxHash == "" && len(r.TxHashes) > 0
	if len(r.Docs) == 0 || (!single && !group) {
		return nil, fmt.Errorf("apply redo record is malformed (tx=%q txs=%d docs=%d)", r.TxHash, len(r.TxHashes), len(r.Docs))
	}
	for _, h := range r.TxHashes {
		if h == "" {
			return nil, fmt.Errorf("apply redo record is malformed (empty tx hash in group)")
		}
	}
	return &r, nil
}

func clearTxApplyRedo(h redoStore) error {
	if err := h.PutSyncKV(txApplyRedoKey, []byte{}); err != nil {
		return fmt.Errorf("clear apply redo: %w", err)
	}
	return nil
}

// writeTxEffects performs the commits that make up an apply's effect: the
// absolute account documents, then one tx_processed marker per tx, in order.
// Idempotent: re-running it with the same inputs converges to the same state.
func writeTxEffects(h redoStore, docs []*Account, txHashes []string, appliedAt int64) error {
	// RAW authoritative write (merge-bypassing). The stage was built from the
	// stored base under LockStateApply, so these absolute docs must win
	// unconditionally; the LWW merge gate is for uncoordinated sync writers
	// only (see DB_OPs/authoritative_write.go).
	entries := make([]struct {
		Key   string
		Value []byte
	}, 0, len(docs))
	for _, doc := range docs {
		val, err := json.Marshal(doc)
		if err != nil {
			return fmt.Errorf("marshal account %s: %w", doc.Address.Hex(), err)
		}
		entries = append(entries, struct {
			Key   string
			Value []byte
		}{Key: Prefix + doc.Address.Hex(), Value: val})
	}
	if err := BatchPutAccountsAuthoritative(entries); err != nil {
		return fmt.Errorf("accounts: %w", err)
	}
	for i, txHash := range txHashes {
		op := markerOp(TxProcessedKey(txHash), appliedAt)
		if err := h.PutSyncKV(string(op.Key), op.Value); err != nil {
			return fmt.Errorf("marker %s (%d/%d written): %w", txHash, i, len(txHashes), err)
		}
	}
	return nil
}

// ErrPartialApply marks an apply whose writes failed part-way: some account
// documents, and possibly some tx markers, may already be written. Only a
// rollback of the block makes that state consistent again.
var ErrPartialApply = errors.New("apply failed part-way; some of its writes may be committed")

// ErrPartialRevoke marks a marker revocation that stopped after revoking some
// markers: those txs are applied with no marker, which no replay handles.
var ErrPartialRevoke = errors.New("marker revocation stopped part-way")

// ErrApplyRedoNotCleared marks an apply that committed every account document
// AND every tx marker, but whose redo record could not be cleared. Its txs are
// applied: a rollback of the block must revoke their markers along with the
// rest, or a replay would skip them over restored balances.
var ErrApplyRedoNotCleared = errors.New("applied and marked, but the apply record could not be cleared")

// refuseIfApplyPending fails when an earlier apply's record is still present: a
// contract transaction whose writes failed (CompletePendingContractApply
// finishes it), or a boot recovery that did not run. Never stack a second apply
// on top of an unresolved one.
func refuseIfApplyPending(h redoStore) error {
	contract, err := pendingContractTx(h)
	if err != nil {
		return err
	}
	if contract != nil {
		return fmt.Errorf("an earlier apply is unresolved, %s: %w", contract.label(), ErrContractApplyPending)
	}
	pending, err := readTxApplyRedo(h)
	if err != nil {
		return err
	}
	if pending != nil {
		return fmt.Errorf("unresolved apply of tx %s is pending; run RecoverPendingTxApply first", applyLabel(pending.hashes()))
	}
	return nil
}

// ApplyTxAtomic commits one transaction's complete effect: every touched
// account document, then the tx_processed marker LAST, bracketed by a redo
// record so a crash between the commits is rolled forward at boot
// (RecoverPendingTxApply) rather than re-applied on a mutated base.
//
// Caller must hold LockStateApply.
//
// On a returned error the redo record is cleared: the caller rolls the block
// back (BlockProcessing planRollback/restoreAfterRevoke), and a leftover record would otherwise re-apply the
// failed tx after that rollback.
func ApplyTxAtomic(c *config.PooledConnection, docs []*Account, txHash string, appliedAt int64) error {
	return ApplyTxGroupAtomic(c, docs, []string{txHash}, appliedAt)
}

// ApplyTxGroupAtomic commits the combined effect of consecutive txs of one
// block: the final document of every account they touched (each written
// once), then one tx_processed marker per tx in block order. The docs must be
// the post-state of applying the txs in that order on the stored base, under
// one continuous hold of LockStateApply.
//
// The same redo record as ApplyTxAtomic brackets the writes, so a crash
// part-way is rolled forward at boot. On a returned error the redo record is
// cleared and some markers of the group may already be written: the caller
// must revoke the markers of every tx in txHashes before restoring balances.
//
// Caller must hold LockStateApply.
func ApplyTxGroupAtomic(_ *config.PooledConnection, docs []*Account, txHashes []string, appliedAt int64) error {
	label := applyLabel(txHashes)
	if len(txHashes) == 0 {
		return fmt.Errorf("ApplyTxGroupAtomic: no txs")
	}
	for _, hash := range txHashes {
		if hash == "" {
			return fmt.Errorf("ApplyTxGroupAtomic %s: empty tx hash", label)
		}
	}
	if len(docs) == 0 {
		return fmt.Errorf("ApplyTxAtomic %s: no account docs staged", label)
	}
	h, err := getHandle(nil)
	if err != nil {
		return fmt.Errorf("ApplyTxAtomic %s: %w", label, err)
	}

	if err := refuseIfApplyPending(h); err != nil {
		return fmt.Errorf("ApplyTxAtomic %s: %w", label, err)
	}

	rec := &txApplyRedo{AppliedAt: appliedAt, Docs: docs}
	if len(txHashes) == 1 {
		rec.TxHash = txHashes[0]
	} else {
		rec.TxHashes = txHashes
	}
	redo, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("ApplyTxAtomic %s: encode redo: %w", label, err)
	}
	if err := h.PutSyncKV(txApplyRedoKey, redo); err != nil {
		return fmt.Errorf("ApplyTxAtomic %s: write redo: %w", label, err)
	}

	if err := writeTxEffects(h, docs, txHashes, appliedAt); err != nil {
		if cerr := clearTxApplyRedo(h); cerr != nil {
			return fmt.Errorf("ApplyTxAtomic %s: %w: %w (and %v)", label, ErrPartialApply, err, cerr)
		}
		return fmt.Errorf("ApplyTxAtomic %s: %w: %w", label, ErrPartialApply, err)
	}

	if err := clearTxApplyRedo(h); err != nil {
		// Effects and markers are committed. A stale record is harmless to
		// recovery (it rewrites identical docs) but blocks the next apply, so
		// surface it, marked so a rollback also revokes these txs' markers.
		return fmt.Errorf("ApplyTxAtomic %s: %w: %w", label, ErrApplyRedoNotCleared, err)
	}
	return nil
}

// RecoverPendingTxApply rolls forward a live apply that was interrupted
// between its account writes and its marker, or a contract transaction
// interrupted anywhere after its record was saved (ApplyContractTx). Call once at
// startup, after the ThebeDB handle and the contract-state writer are wired and
// before anything else that writes accounts or processes blocks.
//
// Returns the recovered tx hash, or the comma-separated hashes of a group
// ("" when nothing was pending). An error means state could not be made
// consistent; the node must not process blocks.
func RecoverPendingTxApply() (string, error) {
	h, err := getHandle(nil)
	if err != nil {
		return "", fmt.Errorf("recover apply: %w", err)
	}
	LockStateApply()
	defer UnlockStateApply()
	return recoverPendingTxApply(h)
}

func recoverPendingTxApply(h redoStore) (string, error) {
	contract, err := pendingContractTx(h)
	if err != nil {
		return "", fmt.Errorf("recover apply: %w", err)
	}
	if contract != nil {
		if _, err := completeContractRecord(h); err != nil {
			return "", fmt.Errorf("recover apply of %s: %w", contract.label(), err)
		}
		return contract.Contract, nil
	}
	pending, err := readTxApplyRedo(h)
	if err != nil {
		return "", fmt.Errorf("recover apply: %w", err)
	}
	if pending == nil {
		return "", nil
	}
	hashes := pending.hashes()
	label := applyLabel(hashes)
	// A present record is always rolled forward. The block rollback paths
	// drop the record (DiscardPendingTxApply) BEFORE they revoke any marker,
	// so a record never outlives the start of a rollback. A revoked marker
	// seen here is therefore stale, from an earlier failed attempt at the
	// same block, and says nothing about this record: discarding on it would
	// leave the record's account writes applied without their markers.
	if err := writeTxEffects(h, pending.Docs, hashes, pending.AppliedAt); err != nil {
		return "", fmt.Errorf("recover apply %s: %w", label, err)
	}
	if err := clearTxApplyRedo(h); err != nil {
		return "", fmt.Errorf("recover apply %s: %w", label, err)
	}
	return strings.Join(hashes, ","), nil
}

// DiscardPendingTxApply drops an in-flight apply record without applying it.
// The block rollback paths call it FIRST, before revoking any marker or
// restoring balances: boot recovery rolls every present record forward, so a
// record must not survive into a rollback. If it fails, the caller must skip
// the rollback and leave the apply for boot recovery to complete.
//
// The record of a contract transaction is never dropped: some of its contract
// state may be written, and only completing it makes the state consistent. That
// is reported as ErrContractApplyPending.
// Caller must hold LockStateApply.
func DiscardPendingTxApply() error {
	h, err := getHandle(nil)
	if err != nil {
		return fmt.Errorf("discard apply: %w", err)
	}
	raw, err := h.GetSyncKV(txApplyRedoKey)
	if err != nil {
		return fmt.Errorf("discard apply: %w", err)
	}
	if len(raw) == 0 {
		return nil
	}
	if contract, perr := pendingContractTx(h); perr != nil {
		return fmt.Errorf("discard apply: %w", perr)
	} else if contract != nil {
		return fmt.Errorf("discard apply: %s: %w", contract.label(), ErrContractApplyPending)
	}
	if err := clearTxApplyRedo(h); err != nil {
		return fmt.Errorf("discard apply: %w", err)
	}
	return nil
}

// WriteTxProcessedMarkers writes applied markers for a set of txs.
// Used by the drain worker for RECON-applied txs: reconciliation's balance
// effects commit through BatchRestoreAccounts, and these markers make those
// txs visible to the live guards and to future delta exclusion — without
// them, a recon re-run after a failed anchor advance re-applies the same
// deltas.
//
// ORDERING (enforced by the caller): markers commit strictly AFTER all
// account chunks of the drain batch. Markers-first + a later account-chunk
// failure would let a recon rerun exclude never-applied txs (permanent skip);
// markers-last fails toward bounded double-apply on retry instead.
//
// Idempotent: re-writing the same marker value is a no-op semantically.
func WriteTxProcessedMarkers(_ *config.PooledConnection, markers map[string]int64) error {
	if len(markers) == 0 {
		return nil
	}
	h, err := getHandle(nil)
	if err != nil {
		return fmt.Errorf("write tx markers: %w", err)
	}
	n := 0
	for hash, appliedAt := range markers {
		op := markerOp(TxProcessedKey(hash), appliedAt)
		if err := h.PutSyncKV(string(op.Key), op.Value); err != nil {
			return fmt.Errorf("write tx markers (%d/%d written): %w", n, len(markers), err)
		}
		n++
	}
	return nil
}

// RevokeTxProcessedMarkers overwrites the given txs' markers with -1
// (rollback path). Runs BEFORE balance restoration: a crash between
// revocation and restore leaves revoked markers over still-applied balances →
// replay re-applies → bounded double-apply, the repairable direction. The
// reverse order would leave applied markers over restored balances → effects
// silently skipped forever.
func RevokeTxProcessedMarkers(_ *config.PooledConnection, txHashes []string) error {
	if len(txHashes) == 0 {
		return nil
	}
	h, err := getHandle(nil)
	if err != nil {
		return fmt.Errorf("revoke markers: %w", err)
	}
	for i, hash := range txHashes {
		op := markerOp(TxProcessedKey(hash), MarkerRevoked)
		if err := h.PutSyncKV(string(op.Key), op.Value); err != nil {
			if i > 0 {
				return fmt.Errorf("revoke markers (%d/%d revoked): %w: %w", i, len(txHashes), ErrPartialRevoke, err)
			}
			return fmt.Errorf("revoke markers (%d/%d revoked): %w", i, len(txHashes), err)
		}
	}
	return nil
}

// WriteBlockProcessedMarker writes the block-level marker.
// This is only a fast-path hint — the per-tx markers carry the actual
// exactly-once guarantee — but it short-circuits whole-block replays cheaply.
func WriteBlockProcessedMarker(_ *config.PooledConnection, blockHash string) error {
	h, err := getHandle(nil)
	if err != nil {
		return fmt.Errorf("block marker %s: %w", blockHash, err)
	}
	op := markerOp(BlockProcessedKey(blockHash), time.Now().UTC().Unix())
	if err := h.PutSyncKV(string(op.Key), op.Value); err != nil {
		return fmt.Errorf("block marker %s: %w", blockHash, err)
	}
	return nil
}

// FilterProcessedTxMarkers returns which of txHashes carry an APPLIED
// tx_processed marker (value-aware: -1 revoked = not processed). Used by
// reconciliation's delta exclusion (I2: never re-apply live-applied txs).
//
// FAIL-CLOSED: any storage error returns (nil, err) — the caller must abort
// delta computation rather than proceed with a partial view, because a
// partial "not processed" answer re-applies live-applied txs (double-count).
//
// ThebeDB: exactly ONE marker population (sync-state KV) — the legacy
// defaultdb dual-read died with mode (a) fresh bootstrap.
func FilterProcessedTxMarkers(txHashes []string) (map[string]bool, error) {
	processed := make(map[string]bool, len(txHashes))
	if len(txHashes) == 0 {
		return processed, nil
	}
	h, err := getHandle(nil)
	if err != nil {
		return nil, fmt.Errorf("marker filter: %w", err)
	}
	for _, hash := range txHashes {
		raw, err := h.GetSyncKV(TxProcessedKey(hash))
		if err != nil {
			return nil, fmt.Errorf("marker filter %s: %w", hash, err) // fail-closed
		}
		if raw == nil {
			continue
		}
		if markerValueApplied(raw) {
			processed[hash] = true
		}
	}
	return processed, nil
}
