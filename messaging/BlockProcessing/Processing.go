package BlockProcessing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"sync"
	"time"

	"gossipnode/DB_OPs"
	"gossipnode/config"
	"gossipnode/config/settings"
	"gossipnode/execbridge"
	"gossipnode/metrics"
	"gossipnode/pkg/diskguard"

	"github.com/JupiterMetaLabs/ion"
	"github.com/ethereum/go-ethereum/common"
	"go.opentelemetry.io/otel/attribute"
)

const (
	LOG_FILE = ""
	TOPIC    = "BlockProcessing"
)

// ErrStaleNonce is returned when a transaction's nonce is lower than the
// account's current DB nonce: the tx was valid at security-check time but the
// account moved on before ProcessBlockLocally ran (race between vote
// validation and execution). NOT skippable on a finalized block — the apply
// loop fails the WHOLE block for determinism (see the DETERMINISM comment in
// ProcessBlockTransactions); catch-up re-applies it.
var ErrStaleNonce = errors.New("stale nonce")

// ErrBlockKeptApplied: every transaction of the block is applied and marked
// and the block committed contract state, but storing the block, or computing
// its state fingerprint, failed. Contract storage has no undo, so the block is
// kept applied rather than rolled back. Applying the same block again skips
// the marked transactions and completes it. A received block does that when it
// arrives again; the producer must do it itself before it starts another
// round, or halt (messaging.ProcessBlockLocally).
var ErrBlockKeptApplied = errors.New("block kept applied: every transaction is applied and contract state committed, but the block is not stored; applying the same block again completes it")

// AccountSnapshot captures the mutable state of an account before block processing begins.
// All three fields must be restored atomically on rollback to prevent nonce/count corruption.
type AccountSnapshot struct {
	Balance     string
	TxNonce     uint64
	TxCountSent uint64
	UpdatedAt   int64
	// Absent: no account existed before the block. The rollback deletes the
	// account rather than writing a zero balance.
	Absent bool
	// Identity, restored too: a tx can adopt a block-carried ART nonce
	// (adoptCarriedNonce) before a later tx fails the block. The other fields
	// let the rollback rebuild an account that existed but is gone.
	Nonce       uint64
	DIDAddress  string
	AccountType string
	CreatedAt   int64
	Metadata    map[string]interface{}
}

// accountSnapshotOf captures doc's mutable state and identity.
func accountSnapshotOf(doc *DB_OPs.Account) AccountSnapshot {
	return AccountSnapshot{
		Balance:     doc.Balance,
		TxNonce:     doc.TxNonce,
		TxCountSent: doc.TxCountSent,
		UpdatedAt:   doc.UpdatedAt,
		Nonce:       doc.Nonce,
		DIDAddress:  doc.DIDAddress,
		AccountType: doc.AccountType,
		CreatedAt:   doc.CreatedAt,
		Metadata:    doc.Metadata,
	}
}

// contractStateCommitted tracks, per block hash, whether applyContractTx durably
// committed contract STORAGE (DB_OPs.ApplyContractTx, contract_apply.go step 8) during
// this block's apply. It is set under the per-block apply lock and cleared when
// ProcessBlockTransactions returns. The store-failure path reads it to decide
// whether a rollback can be complete: contract storage has no undo, so an
// accounts-only rollback of a contract block would silently diverge (review B2).
var (
	contractStateCommittedMu sync.Mutex
	contractStateCommitted   = make(map[common.Hash]bool)
)

func markContractStateCommitted(blockHash common.Hash) {
	contractStateCommittedMu.Lock()
	contractStateCommitted[blockHash] = true
	contractStateCommittedMu.Unlock()
}

func didCommitContractState(blockHash common.Hash) bool {
	contractStateCommittedMu.Lock()
	defer contractStateCommittedMu.Unlock()
	return contractStateCommitted[blockHash]
}

func clearContractStateCommitted(blockHash common.Hash) {
	contractStateCommittedMu.Lock()
	delete(contractStateCommitted, blockHash)
	contractStateCommittedMu.Unlock()
}

// decideStoreFailure implements the D-858 B2 rule for a store failure that occurs
// AFTER the block's transactions were applied. rollbackApplied can only restore
// ACCOUNT docs; if the block committed contract STORAGE (applyContractTx
// step 8 writes it durably, with no undo), an accounts-only rollback
// would revert balances while leaving storage mutated — a silent divergence worse than
// not rolling back. So:
//   - contract-bearing block (didCommitContractState) → REFUSE the incomplete rollback
//     and fail closed; rollbackApplied is NOT called. Returns (refusal error, false).
//   - non-contract block → rollbackApplied() reverts it. Returns (store error, plus
//     the rollback's own error if it could not complete, true).
//
// Extracted from ProcessBlockTransactionsAndStore so the decision is unit-testable
// without a live DB (review B8). The bool is whether a rollback was attempted.
func decideStoreFailure(_ context.Context, blockHash common.Hash, blockNumber uint64, serr error, rollbackApplied func() error) (error, bool) {
	if didCommitContractState(blockHash) {
		// Every tx is applied and marked: the state is the complete post-block
		// state, and the idempotent store completes when the block arrives
		// again. Contract storage has no undo, so do not roll back; nothing is
		// partial, so do not halt either.
		return fmt.Errorf("block %d: store failed after contract-state commit — refusing incomplete rollback: %w: %w", blockNumber, ErrBlockKeptApplied, serr), false
	}
	if rbErr := rollbackApplied(); rbErr != nil {
		return fmt.Errorf("block %d: store failed after apply: %w; rollback: %w", blockNumber, serr, rbErr), true
	}
	return fmt.Errorf("block %d: store failed after apply, rolled back (fail closed): %w", blockNumber, serr), true
}

// txStage accumulates one transaction's account mutations in memory so they can
// commit in a SINGLE accountsdb ExecAll together with the tx_processed marker.
// Keeping balances and the marker in one commit means either the whole tx
// lands or none of it does, so a crash mid-transaction cannot leave
// partially-applied balances without a marker.
//
// get is READ-THROUGH: an account already staged by an earlier step of the SAME
// tx (self-transfer, sender==coinbase, recipient==zkvm, ...) returns the staged
// document, so later steps observe earlier mutations exactly as they did under
// sequential commits.
type txStage struct {
	conn  *config.PooledConnection
	docs  map[common.Address]*DB_OPs.Account
	order []common.Address // ExecAll op ordering = first-touch order (deterministic)
}

func newTxStage(conn *config.PooledConnection) *txStage {
	return &txStage{conn: conn, docs: make(map[common.Address]*DB_OPs.Account)}
}

// get returns the staged document for addr, falling back to the committed DB
// state for accounts this tx has not touched yet.
func (s *txStage) get(addr common.Address) (*DB_OPs.Account, error) {
	if doc, ok := s.docs[addr]; ok {
		return doc, nil
	}
	return DB_OPs.GetAccount(s.conn, addr)
}

// put stages the (mutated) document. No DB write happens here.
func (s *txStage) put(doc *DB_OPs.Account) {
	if _, ok := s.docs[doc.Address]; !ok {
		s.order = append(s.order, doc.Address)
	}
	s.docs[doc.Address] = doc
}

// staged returns the documents in first-touch order for the atomic commit.
func (s *txStage) staged() []*DB_OPs.Account {
	out := make([]*DB_OPs.Account, 0, len(s.order))
	for _, addr := range s.order {
		out = append(out, s.docs[addr])
	}
	return out
}

// exists reports whether addr is staged or stored. A staged account counts as
// existing: with a shared group stage, an account created or funded by an
// earlier tx of the group is not in the store yet.
func (s *txStage) exists(addr *common.Address) (bool, error) {
	if addr != nil {
		if _, ok := s.docs[*addr]; ok {
			return true, nil
		}
	}
	return accountExists(addr, s.conn)
}

// groupedApplyOpBudget bounds one group commit: distinct staged accounts plus
// one marker per tx. Same bound as the reconciliation group commit. A
// variable so tests can force a flush part-way through a block.
var groupedApplyOpBudget = 1000

// applyGroup is a run of consecutive value-transfer txs of one block applied
// on one shared stage and committed together by DB_OPs.ApplyTxGroupAtomic.
// The block loop holds DB_OPs.LockStateApply for the group's whole life, so
// the stage stays an exact view of stored state plus the group's own effects.
type applyGroup struct {
	stage  *txStage
	hashes []string // txs whose effects are staged, in block order
}

func newApplyGroup(conn *config.PooledConnection) *applyGroup {
	return &applyGroup{stage: newTxStage(conn)}
}

// ops is the group's commit size: staged accounts plus markers.
func (g *applyGroup) ops() int { return len(g.stage.order) + len(g.hashes) }

// groupedApplyEnabled reports whether block txs use group commits
// (features.grouped_apply_commit). Unloaded settings use the default, on.
// A variable so tests can pin either mode.
var groupedApplyEnabled = func() bool {
	if !settings.IsLoaded() {
		return true
	}
	return settings.Get().Features.GroupedApplyCommit
}

// adoptCarriedNonce converges addr's stored ART identity nonce to the value the
// block carries for it (see ZKBlock.AccountNonces). The sequencer stamps every
// touched account with its canonical nonce; a node whose stored value differs —
// a historical per-node mint, or a gap filled locally — adopts the carried
// value so the Fastsync AccountSync key matches fleet-wide. Identity-only:
// balances and tx counters are never touched. Missing account, no carried
// value, or already-equal are all no-ops; the staged doc commits atomically
// with the rest of the tx via ApplyTxAtomic.
func adoptCarriedNonce(ctx context.Context, stage *txStage, addr *common.Address, carried map[common.Address]uint64) {
	if addr == nil || len(carried) == 0 {
		return
	}
	nonce, ok := carried[*addr]
	if !ok || nonce == 0 {
		return
	}
	doc, err := stage.get(*addr)
	if err != nil || doc == nil {
		return // missing account: creation (with the carried nonce) is handled by the caller
	}
	if doc.Nonce == nonce {
		return
	}
	old := doc.Nonce
	doc.Nonce = nonce
	stage.put(doc)
	logger().Info(ctx, "Adopted block-carried ART nonce (identity heal)",
		ion.String("account", addr.Hex()),
		ion.Uint64("old_nonce", old),
		ion.Uint64("new_nonce", nonce),
		ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
		ion.String("topic", TOPIC),
		ion.String("function", "BlockProcessing.adoptCarriedNonce"),
	)
}

var (
	txProcessingLocks = make(map[string]*sync.Mutex)
	txLocksGuard      = sync.Mutex{}

	// Configurable defaults that can be adjusted as needed.
	//
	// DefaultGasLimit is NOT the fee-path fallback — that is
	// config.FallbackTxGasLimit, applied inside config.GasFee /
	// config.EffectiveGasLimit, which is the single source of truth shared with
	// validation and reconciliation. The two must stay equal (both 21000); this
	// copy exists only for callers outside the fee path.
	DefaultGasLimit       = int64(21000)
	DefaultGasPrice       = int64(1000000000) // 1 Gwei
	CreateMissingAccounts = true              // Set to false to disable automatic DID creation
)

// getTransactionLock gets or creates a mutex for a specific transaction
func getTransactionLock(txHash string) *sync.Mutex {
	txLocksGuard.Lock()
	defer txLocksGuard.Unlock()

	if _, exists := txProcessingLocks[txHash]; !exists {
		txProcessingLocks[txHash] = &sync.Mutex{}
	}
	return txProcessingLocks[txHash]
}

// cleanupTransactionLock removes a transaction lock when no longer needed
func cleanupTransactionLock(txHash string) {
	txLocksGuard.Lock()
	defer txLocksGuard.Unlock()

	delete(txProcessingLocks, txHash)
}

// ─── Per-block-hash apply lock ────────────────────────────────────────────────
//
// blockApplyLock serializes ProcessBlockTransactions per block hash so a block
// delivered more than once — direct stream + gossip near-simultaneously, a
// re-flood, or live delivery racing catch-up — is applied EXACTLY ONCE. Without
// it, two goroutines run the full apply for the same block and each credits the
// balances; the double-credit is timing-dependent, so nodes diverge. The lock is
// held across the whole apply (the already-processed check + balance writes +
// marker commit), making that sequence atomic per block hash. Different block
// hashes take different locks and still process in parallel.
//
// Reference-counted so an entry is removed once no goroutine holds or waits on
// it (no unbounded growth). refs is guarded by blockApplyLocksMu, so a concurrent
// acquirer always shares the same *blockApplyLock and a release cannot delete a
// lock another goroutine is about to use.
type blockApplyLock struct {
	mu   sync.Mutex
	refs int
}

var (
	blockApplyLocks   = make(map[string]*blockApplyLock)
	blockApplyLocksMu sync.Mutex
)

// acquireBlockApplyLock locks the per-hash apply lock and returns its release func.
func acquireBlockApplyLock(blockHash string) func() {
	blockApplyLocksMu.Lock()
	l, ok := blockApplyLocks[blockHash]
	if !ok {
		l = &blockApplyLock{}
		blockApplyLocks[blockHash] = l
	}
	l.refs++
	blockApplyLocksMu.Unlock()

	l.mu.Lock()

	return func() {
		l.mu.Unlock()
		blockApplyLocksMu.Lock()
		l.refs--
		if l.refs == 0 {
			delete(blockApplyLocks, blockHash)
		}
		blockApplyLocksMu.Unlock()
	}
}

// affectedAccountsForBlock returns every account a block's application can touch,
// and therefore every account that MUST be snapshotted into originalState for a
// clean rollback: each tx sender and (non-nil) recipient, the coinbase and zkvm
// addresses, AND every fee-recipient the reward split credits.
//
// D-67: the FeeRecipients term is load-bearing. config.SplitFee credits each
// FeeRecipient (the cert signers' reward addresses — normally none of the tx
// senders/receivers/coinbase/zkvm) per tx. If they are not in originalState,
// BOTH rollback paths (the in-loop tx-failure path and the post-apply
// fingerprint path) restore everything EXCEPT the reward credits, leaving them
// applied — and a re-delivery credits them a SECOND time (a certain double-credit
// divergence, strictly worse than a clean halt). Coinbase is included, so
// SplitFee's no-recipients coinbase fallback is covered.
//
// Nil tx.From / CoinbaseAddr / ZKVMAddr are guarded (the caller validates them
// upstream, but the guard keeps this helper pure and unit-testable).
func affectedAccountsForBlock(block *config.ZKBlock) map[common.Address]bool {
	m := make(map[common.Address]bool)
	for _, tx := range block.Transactions {
		if tx.From != nil {
			m[*tx.From] = true
		}
		if tx.To != nil { // nil for contract deployments — no recipient account
			m[*tx.To] = true
		}
	}
	if block.CoinbaseAddr != nil {
		m[*block.CoinbaseAddr] = true
	}
	if block.ZKVMAddr != nil {
		m[*block.ZKVMAddr] = true
	}
	for _, fr := range block.FeeRecipients {
		m[fr.Addr] = true
	}
	return m
}

// ProcessBlockTransactions processes all transactions in a block atomically
// If any transaction fails, all are rolled back. It does NOT persist the block —
// the caller stores it afterward. Prefer ProcessBlockTransactionsAndStore for the
// live/receive/sync paths so a store failure is rolled back atomically (D-858).
func ProcessBlockTransactions(logger_ctx context.Context, block *config.ZKBlock, accountsClient *config.PooledConnection) error {
	return processBlockTransactions(logger_ctx, block, accountsClient, nil)
}

// ProcessBlockTransactionsAndStore applies the block and, on success, persists it
// via store() BEFORE the block-processed marker is written. If store() fails after
// the transactions were applied, the ENTIRE block is rolled back — balances,
// tx_nonce, tx_count_sent, coinbase/zkvm/fee-recipient credits, and the per-tx
// markers — with the same fail-closed machinery as a state-fingerprint mismatch,
// and any projection the failed store enqueued to the outbox is dropped. This is
// the guard for the block-858 duplicate-height incident, where a second candidate's
// transactions (value + deterministic fee split) were applied and then StoreZKBlock
// failed on uq_txn_block_index (23505); the old caller returned without rolling
// back, advancing the sender's nonce/tx_count_sent and the reward credits on the
// sequencer ONLY, causing fleet-wide STATE DIVERGENCE recoverable only by
// re-seeding validators. store may be nil (apply-only, legacy behavior).
func ProcessBlockTransactionsAndStore(logger_ctx context.Context, block *config.ZKBlock, accountsClient *config.PooledConnection, store func() error) error {
	return processBlockTransactions(logger_ctx, block, accountsClient, store)
}

// diskCheck is the disk guard; a seam for tests.
var diskCheck = diskguard.Check

func processBlockTransactions(logger_ctx context.Context, block *config.ZKBlock, accountsClient *config.PooledConnection, store func() error) error {
	entryTime := time.Now()
	// Hold the block-apply gate for the whole apply (transactions, rollback,
	// post-apply checks, apply-halt record), so shutdown never closes ThebeDB
	// in the middle of it (DB_OPs.CloseThebeDBGated).
	DB_OPs.EnterBlockApply()
	defer DB_OPs.ExitBlockApply()

	// Every transaction credits the coinbase and zkVM addresses; a block that
	// carries transactions without them cannot be applied. Checked before any
	// state is touched (the apply loop dereferences both).
	if block == nil {
		return fmt.Errorf("apply: nil block")
	}
	// The tip repair must not count this height while its markers may still
	// be revoked (DB_OPs.repairTipForward).
	defer DB_OPs.BeginBlockApply(block.BlockNumber)()
	if len(block.Transactions) > 0 && (block.CoinbaseAddr == nil || block.ZKVMAddr == nil) {
		return fmt.Errorf("apply: block %d (%s) has transactions but no coinbase or zkVM address",
			block.BlockNumber, block.BlockHash.Hex())
	}
	// A node that could not roll a block back holds its partial effects;
	// applying anything on top would build on state no other node has. The
	// halt survives a restart; an unreadable halt record fails closed.
	if reason, herr := ApplyHaltReason(); herr != nil {
		return fmt.Errorf("apply block %d: %w (fail closed)", block.BlockNumber, herr)
	} else if reason != "" {
		return fmt.Errorf("apply block %d: %w (%s)", block.BlockNumber, ErrApplyHalted, reason)
	}
	// A store that latched as diverged (ThebeDB ErrDiverged) accepts no
	// writes: halt here, with the reason, rather than fail write by write.
	if serr := HaltIfStoreDiverged(logger_ctx); serr != nil {
		return fmt.Errorf("apply block %d: %w", block.BlockNumber, serr)
	}
	// Serialize concurrent applies of the SAME block so it is applied exactly
	// once no matter how many copies arrive (multi-transport delivery, re-flood,
	// or live delivery racing catch-up). Held across the already-processed check
	// and the full apply below, so a second caller blocks here and then observes
	// the committed block marker and returns without re-crediting balances.
	releaseBlockLock := acquireBlockApplyLock(block.BlockHash.Hex())
	defer releaseBlockLock()

	// Clear the per-block contract-state-committed flag on exit (review B2). Set by
	// applyContractTx when it durably commits contract storage; read by the
	// store-failure path to refuse an incomplete (accounts-only) rollback.
	defer clearContractStateCommitted(block.BlockHash)

	// Record trace span and close it
	span_ctx, span := logger().Tracer("BlockProcessing").Start(logger_ctx, "BlockProcessing.ProcessBlockTransactions")
	defer span.End()

	// applyStart keeps Go's monotonic clock reading (UTC() strips it), so the
	// phase timings cannot go negative or skew on a wall-clock step.
	applyStart := time.Now()
	startTime := applyStart.UTC()
	span.SetAttributes(
		attribute.Int64("block_number", int64(block.BlockNumber)),
		attribute.String("block_hash", block.BlockHash.Hex()),
		attribute.Int("transaction_count", len(block.Transactions)),
	)

	// One "Block apply phases" summary per applied block (success or failure);
	// none for a block that was already applied.
	phases := newApplyPhases(entryTime, applyStart)
	applyOutcome := "failed"
	defer func() {
		if phases != nil {
			total := phases.emit(span_ctx, block, applyOutcome)
			if applyOutcome == "success" {
				// jmdn_block_apply_duration_seconds: successful applies only.
				phases.observe(total)
			}
		}
	}()

	// Check if block was already processed.
	// Dual-read value-aware guard (accountsdb authoritative, defaultdb
	// legacy) — the old Exists→Read path only ever saw defaultdb.
	blockKey := DB_OPs.BlockProcessedKey(block.BlockHash.Hex())
	processed, err := DB_OPs.IsMarkerApplied(accountsClient, blockKey)
	if err != nil {
		// Fail closed: a marker read error means we cannot prove the block is
		// NOT already applied. Proceeding would re-apply on a transient storage
		// error → double credit (audit STO-11). Abort; retried when healthy.
		return fmt.Errorf("block-processed marker read failed (fail closed): %w", err)
	}
	if processed {
		phases = nil
		span.SetAttributes(attribute.String("status", "already_processed"))
		duration := time.Since(startTime).Seconds()
		span.SetAttributes(attribute.Float64("duration", duration))
		logger().Info(span_ctx, "Block already processed, skipping",
			ion.String("block_hash", block.BlockHash.Hex()),
			ion.Int64("block_number", int64(block.BlockNumber)),
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("topic", TOPIC),
			ion.String("function", "BlockProcessing.ProcessBlockTransactions"),
		)
		// The block's effects ARE applied (marker proves it) — give the applied
		// anchor a chance to catch up if this duplicate is the contiguous next.
		advanceAppliedAnchor(span_ctx, accountsClient, block.BlockNumber)
		return nil
	}
	phases.mark(phaseMarkerCheck)

	// Disk guard (2026-11-30 incident): refuse the block before it touches
	// state while a data volume is nearly full. Retryable: nothing is written,
	// the node falls behind and applies the block once space is freed. It runs
	// after the already-processed check, so a duplicate of an applied block is
	// still answered "already applied" (only reads happen before this point).
	// The producer bypasses it only to complete a block it has already applied
	// (applyProducedBlock), where refusing would halt it.
	if logger_ctx == nil || !diskguard.Bypassed(logger_ctx) {
		if derr := diskCheck(); derr != nil {
			span.SetAttributes(attribute.String("status", "disk_low"))
			return fmt.Errorf("apply block %d: %w", block.BlockNumber, derr)
		}
	}

	// A contract transaction whose writes failed earlier in this process is
	// completed from its record first: the marker prefilter, the rollback snapshot
	// and the execution below must not read its half-written state.
	if cerr := completePendingContractTx(span_ctx); cerr != nil {
		span.SetAttributes(attribute.String("status", "contract_apply_pending"))
		return fmt.Errorf("apply block %d: %w", block.BlockNumber, cerr)
	}

	// Per-call duplicate tracking. Blocks with different hashes apply
	// concurrently, so this must not be shared between calls.
	seenInBlock := make(map[string]bool, len(block.Transactions))

	// Canonical ART identity nonces carried by the block (sequencer-stamped, see
	// DB_OPs.EnrichBlockAccountNonces). Used below to (a) create accounts this
	// block funds with the SAME identity on every node, and (b) adopt the
	// sequencer's nonce when a stored account carries a different one. Empty for
	// blocks from a pre-upgrade sequencer — creation then fails as before (no
	// local minting fallback: that is the divergence this removes).
	accountNonces := make(map[common.Address]uint64, len(block.AccountNonces))
	maxCarriedOrdinal := uint64(0)
	for _, an := range block.AccountNonces {
		accountNonces[an.Address] = an.Nonce
		if an.Nonce < DB_OPs.ARTOrdinalMax && an.Nonce > maxCarriedOrdinal {
			maxCarriedOrdinal = an.Nonce
		}
	}
	if maxCarriedOrdinal > 0 {
		// Failover insurance: any node that later becomes the sequencer must
		// continue the ordinal sequence past everything it has seen. Non-fatal.
		if err := DB_OPs.BumpARTOrdinalFloor(maxCarriedOrdinal + 1); err != nil {
			logger().Warn(span_ctx, "Failed to bump ART ordinal floor (failover insurance only)",
				ion.Uint64("floor", maxCarriedOrdinal+1),
				ion.String("error", err.Error()),
				ion.String("function", "BlockProcessing.ProcessBlockTransactions"))
		}
	}

	phases.mark(phasePrep)

	// Store original state to enable rollback - captures balance + nonce + txcount atomically
	originalState := make(map[common.Address]AccountSnapshot)
	affectedAccounts := affectedAccountsForBlock(block)

	span.SetAttributes(attribute.Int("affected_accounts", len(affectedAccounts)))

	// Fetch and store original state BEFORE any processing. An account that
	// does not exist yet is Absent: the rollback deletes it.
	for addr := range affectedAccounts {
		snap, err := snapshotAccount(accountsClient, addr)
		if err != nil {
			// FAIL CLOSED: a transient/real read error (timeout, connection) is NOT
			// proof the account is absent. Recording it Absent would make a later
			// rollback DELETE a real, funded account. Nothing has been applied yet
			// at this point, so abort cleanly and let the block be retried.
			return fmt.Errorf("block %d: rollback-snapshot capture failed for %s: %w (fail closed — not assuming the account is absent)",
				block.BlockNumber, addr.Hex(), err)
		}
		originalState[addr] = snap
	}
	phases.mark(phaseSnapshot)
	span.SetAttributes(attribute.Int("sorted_transactions", len(block.Transactions)))

	logger().Info(span_ctx, "Starting block processing",
		ion.String("block_hash", block.BlockHash.Hex()),
		ion.Int64("block_number", int64(block.BlockNumber)),
		ion.Int("transaction_count", len(block.Transactions)),
		ion.Int("affected_accounts", len(affectedAccounts)),
		ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
		ion.String("topic", TOPIC),
		ion.String("function", "BlockProcessing.ProcessBlockTransactions"),
	)

	// Resolve the whole block's tx_processed markers in ONE dual-DB batch
	// lookup (value-aware: -1 = revoked = not processed). Replaces the per-tx
	// Exists() calls, which read only defaultdb and flipped the session DB
	// twice per transaction. FAIL CLOSED: processing without the guard set
	// risks re-applying already-applied txs — the exact corruption this guard
	// exists to remove.
	blockTxHashes := make([]string, 0, len(block.Transactions))
	for i := range block.Transactions {
		blockTxHashes = append(blockTxHashes, block.Transactions[i].Hash.String())
	}
	liveApplied, err := DB_OPs.FilterProcessedTxMarkers(blockTxHashes)
	if err != nil {
		span.RecordError(err)
		span.SetAttributes(attribute.String("status", "marker_prefilter_failed"))
		return fmt.Errorf("block %d: tx_processed marker prefilter failed (fail closed): %w", block.BlockNumber, err)
	}
	// Transactions of an earlier attempt at this block are skipped below, so
	// they cannot flag the block again. If one of them committed contract state,
	// a failure of this attempt must still refuse the rollback and halt.
	if len(liveApplied) > 0 {
		committed, cerr := DB_OPs.BlockCommittedContractState(block.BlockHash.Hex())
		if cerr != nil {
			span.RecordError(cerr)
			return fmt.Errorf("block %d: %w (fail closed)", block.BlockNumber, cerr)
		}
		if committed {
			markContractStateCommitted(block.BlockHash)
		}
	}
	phases.mark(phasePrefilter)

	// Track successfully processed transactions for rollback bookkeeping (their
	// markers must be revoked if a later tx hard-fails).
	successfullyProcessedTxs := make([]string, 0, len(block.Transactions))

	// Grouped apply: consecutive value-transfer txs share one stage and one
	// commit, so an account touched by many txs of the block (fee recipients,
	// the zkVM, a busy sender) is written once per group instead of once per
	// tx. Txs still apply one by one, in block order, on the running staged
	// state, so the result is the same as committing each tx separately.
	// LockStateApply is held from the group's first tx until it is committed
	// or discarded.
	grouped := groupedApplyEnabled()
	var group *applyGroup
	var groupTxs []string // every tx handled by the open group, in block order
	discardGroup := func() {
		if group == nil {
			return
		}
		group, groupTxs = nil, nil
		DB_OPs.UnlockStateApply()
	}
	defer discardGroup()
	// flushGroup commits the open group and releases the lock. Its txs join
	// successfullyProcessedTxs even when the commit fails: a failed group
	// commit may have written some of their markers, and the rollback must
	// revoke those before balances are restored.
	flushGroup := func() error {
		if group == nil {
			return nil
		}
		g, txs := group, groupTxs
		group, groupTxs = nil, nil
		defer DB_OPs.UnlockStateApply()
		successfullyProcessedTxs = append(successfullyProcessedTxs, txs...)
		if len(g.hashes) == 0 {
			return nil
		}
		if err := DB_OPs.ApplyTxGroupAtomic(accountsClient, g.stage.staged(), g.hashes, time.Now().UTC().Unix()); err != nil {
			return fmt.Errorf("group commit of %d txs failed: %w", len(g.hashes), err)
		}
		return nil
	}

	// Process all transactions exactly as ordered by the Sequencer
	// If ANY fails, rollback ALL affected accounts
	for i, tx := range block.Transactions {
		// Check if this transaction was already processed within this block
		if seenInBlock[tx.Hash.Hex()] {
			logger().Warn(span_ctx, "Duplicate transaction in block, skipping",
				ion.String("tx_hash", tx.Hash.Hex()),
				ion.Int("tx_index", i),
				ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
				ion.String("topic", TOPIC),
				ion.String("function", "BlockProcessing.ProcessBlockTransactions"),
			)
			continue
		}
		seenInBlock[tx.Hash.Hex()] = true

		// Check if this transaction was already processed in a previous block
		// (or an earlier attempt at this one) — in-memory set from the
		// block-level dual-DB prefilter above.
		if liveApplied[tx.Hash.String()] {
			logger().Warn(span_ctx, "Transaction already processed in previous block, skipping",
				ion.String("tx_hash", tx.Hash.Hex()),
				ion.Int("tx_index", i),
				ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
				ion.String("topic", TOPIC),
				ion.String("function", "BlockProcessing.ProcessBlockTransactions"),
			)
			continue
		}

		// Process the transaction with span context. Contract txs keep their
		// own commit (applyContractTx), so an open group is committed first.
		var Process_err error
		// ownCommit: Process_err, if any, came from this tx's own
		// processTransaction (which commits on its own), not from flushing
		// the open group first. Only then can the error be this tx's commit.
		ownCommit := false
		inGroup := grouped && !(execbridge.Enabled() && execbridge.Get().IsContractTx(&tx))
		if inGroup {
			if group == nil {
				lockStart := time.Now()
				DB_OPs.LockStateApply()
				phases.lockWait += time.Since(lockStart)
				group = newApplyGroup(accountsClient)
			}
			staged := len(group.hashes)
			Process_err = processTransaction(span_ctx, tx, *block.CoinbaseAddr, *block.ZKVMAddr, block.FeeRecipients, accountsClient, block.Timestamp, block.BlockNumber, block.BlockHash, i, accountNonces, group)
			// A tx found already applied (marker written by another path
			// after the prefilter) stages nothing and is not tracked: its
			// marker belongs to that earlier apply, and a rollback of this
			// block must not revoke it.
			if Process_err == nil && len(group.hashes) > staged {
				groupTxs = append(groupTxs, tx.Hash.Hex())
				if group.ops() >= groupedApplyOpBudget {
					Process_err = flushGroup()
				}
			}
		} else if Process_err = flushGroup(); Process_err == nil {
			ownCommit = true
			Process_err = processTransaction(span_ctx, tx, *block.CoinbaseAddr, *block.ZKVMAddr, block.FeeRecipients, accountsClient, block.Timestamp, block.BlockNumber, block.BlockHash, i, accountNonces, nil)
		}
		if Process_err != nil {
			// Nothing of an open group is written yet; drop it and release
			// the lock before the rollback below takes it again.
			discardGroup()

			// DETERMINISM ON FINALIZED BLOCKS: a 2f+1 block is a canonical, agreed
			// transaction sequence — every node MUST apply every tx or state
			// diverges SILENTLY. The node's sync fingerprint is a Merkle root over
			// BLOCK HASHES, not account balances (internal/merkle), so a tx skipped
			// here is invisible to the sync monitor and never self-heals. Therefore
			// NO per-tx skip is permitted: ANY failure — INCLUDING a stale nonce
			// (a race with PoTS / concurrent block processing) — rolls back and
			// fails the WHOLE block. Nothing partial is stored, the head does not
			// advance, the node lags, and catch-up (FastsyncV2, which applies all
			// txs unconditionally) re-applies the block deterministically. Failing
			// loud and self-healing is correct; the previous "skip the stale-nonce
			// tx and keep the block" behaviour is exactly what produced fleet-wide
			// balance divergence at matching block heights.
			if errors.Is(Process_err, ErrStaleNonce) {
				logger().Warn(span_ctx, "Stale nonce on finalized-block tx — failing the WHOLE block for determinism (catch-up re-applies)",
					ion.String("tx_hash", tx.Hash.Hex()),
					ion.Int("tx_index", i),
					ion.String("error", Process_err.Error()),
					ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
					ion.String("topic", TOPIC),
					ion.String("function", "BlockProcessing.ProcessBlockTransactions"),
				)
			}

			// A contract transaction whose record is saved WILL be applied: it is
			// completed from the record by the next apply on this node, or at boot.
			// The txs before it are applied and marked, so nothing is rolled back
			// and nothing halts; applying this block again continues after it.
			if errors.Is(Process_err, DB_OPs.ErrContractApplyPending) {
				span.RecordError(Process_err)
				span.SetAttributes(attribute.String("status", "contract_apply_pending"))
				logger().Error(span_ctx, "A recorded contract transaction is not fully written (the error names it and its block) — keeping this block's applied prefix; the transaction is completed from its record when a block is applied next, or at restart",
					Process_err,
					ion.String("tx_hash", tx.Hash.Hex()),
					ion.Int("tx_index", i),
					ion.Int64("block_number", int64(block.BlockNumber)),
					ion.String("topic", TOPIC),
					ion.String("function", "BlockProcessing.ProcessBlockTransactions"),
				)
				for _, txHash := range successfullyProcessedTxs {
					cleanupProcessingMarkers(span_ctx, accountsClient, txHash)
				}
				return fmt.Errorf("block processing failed at transaction %d/%d (hash: %s): %w", i+1, len(block.Transactions), tx.Hash.Hex(), Process_err)
			}

			// A contract transaction of this block already committed storage,
			// which no rollback can undo: refuse, halt apply, resync.
			if rerr := refuseIncompleteRollback(span_ctx, block.BlockHash, block.BlockNumber, Process_err); rerr != nil {
				span.RecordError(rerr)
				span.SetAttributes(attribute.String("status", "rollback_refused_contract_state"))
				logger().Error(span_ctx, "Transaction failed after this block committed contract state — REFUSING incomplete rollback and halting block apply; this node must be resynced",
					rerr,
					ion.String("tx_hash", tx.Hash.Hex()),
					ion.Int("tx_index", i),
					ion.Int64("block_number", int64(block.BlockNumber)),
					ion.String("topic", TOPIC),
					ion.String("function", "BlockProcessing.ProcessBlockTransactions"),
				)
				cleanupProcessingMarkers(span_ctx, accountsClient, tx.Hash.Hex())
				return fmt.Errorf("block processing failed at transaction %d/%d (hash: %s): %w", i+1, len(block.Transactions), tx.Hash.Hex(), rerr)
			}

			// ATOMICITY: If any transaction fails, roll back ALL affected accounts
			span.RecordError(Process_err)
			span.SetAttributes(attribute.String("status", "failed"), attribute.String("failed_tx_hash", tx.Hash.Hex()), attribute.Int("failed_tx_index", i))

			logger().Error(span_ctx, "Transaction failed, rolling back entire block",
				Process_err,
				ion.String("tx_hash", tx.Hash.Hex()),
				ion.Int("tx_index", i),
				ion.Int("total_transactions", len(block.Transactions)),
				ion.Int("successful_before_failure", len(successfullyProcessedTxs)),
				ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
				ion.String("topic", TOPIC),
				ion.String("function", "BlockProcessing.ProcessBlockTransactions"),
			)

			// The prefix's txs committed atomically WITH their markers, so
			// the markers are durable before this rollback runs. Revoke them
			// (overwrite with -1) BEFORE restoring balances — otherwise a replay
			// would skip txs 1..k against rolled-back balances (permanent
			// silent skip, worse than a bounded double-apply).
			//
			// ORDER IS LOAD-BEARING: revoke-then-restore. A crash between the two
			// leaves revoked markers over still-applied balances → replay
			// re-applies → bounded double-apply (the repairable direction). The
			// reverse order's crash leaves applied markers over restored
			// balances → permanent skip.
			//
			// If revocation itself fails, ABORT the rollback: applied+marked is a
			// CONSISTENT state (replay skips the prefix, retries only the failed
			// tx). Restoring balances under live markers would not be. The one
			// exception is a commit that failed part-way (DB_OPs.ErrPartialApply):
			// its writes have no marker, so block apply halts (rollbackAbandoned).
			//
			// The revoke+restore pair runs under the state-apply lock: the
			// reconciliation applier reads markers to decide what to apply, so
			// it must never observe revoked markers over not-yet-restored
			// balances (it would re-apply effects that are still present).
			//
			// The pending apply record is dropped FIRST, before any marker is
			// revoked. Boot recovery always rolls a present record forward, so
			// a record must never survive into a state where its effects are
			// being undone. A crash after the drop leaves applied balances with
			// applied markers (consistent); if the drop fails, nothing is
			// revoked or restored and boot recovery completes the apply.
			//
			// The rollback's reads run FIRST, before anything is dropped or
			// revoked: if one fails, nothing has changed and the applied+marked
			// prefix stays consistent, exactly as for a failed revocation.
			DB_OPs.LockStateApply()
			plan, planErr := planRollback(originalState, accountsClient)
			if planErr != nil {
				DB_OPs.UnlockStateApply()
				span.RecordError(planErr)
				span.SetAttributes(attribute.String("status", "rollback_read_failed"))
				if herr := rollbackAbandoned(span_ctx, block.BlockHash, block.BlockNumber, Process_err, planErr); herr != nil {
					cleanupProcessingMarkers(span_ctx, accountsClient, tx.Hash.Hex())
					return fmt.Errorf("block processing failed at transaction %d/%d (hash: %s): %w; rollback: %w", i+1, len(block.Transactions), tx.Hash.Hex(), Process_err, herr)
				}
				logger().Error(span_ctx, "Rollback could not read the accounts it restores — SKIPPING marker revocation and balance rollback (applied+marked prefix stays consistent)",
					planErr,
					ion.Int("prefix_txs", len(successfullyProcessedTxs)),
					ion.String("failed_tx_hash", tx.Hash.Hex()),
					ion.String("topic", TOPIC),
					ion.String("function", "BlockProcessing.ProcessBlockTransactions"),
				)
				cleanupProcessingMarkers(span_ctx, accountsClient, tx.Hash.Hex())
				return fmt.Errorf("block processing failed at transaction %d/%d (hash: %s): %w (rollback reads failed: %v — prefix left applied+marked)",
					i+1, len(block.Transactions), tx.Hash.Hex(), Process_err, planErr)
			}
			if discardErr := DB_OPs.BeginBlockRollback(block.BlockHash); discardErr != nil {
				DB_OPs.UnlockStateApply()
				span.RecordError(discardErr)
				span.SetAttributes(attribute.String("status", "apply_record_discard_failed"))
				// After a partial commit, a running node must not try the block
				// again: the next attempt's rollback would drop the record boot
				// recovery needs and keep the half-applied tx for good.
				if herr := rollbackAbandoned(span_ctx, block.BlockHash, block.BlockNumber, Process_err, discardErr); herr != nil {
					cleanupProcessingMarkers(span_ctx, accountsClient, tx.Hash.Hex())
					return fmt.Errorf("block processing failed at transaction %d/%d (hash: %s): %w; rollback: %w", i+1, len(block.Transactions), tx.Hash.Hex(), Process_err, herr)
				}
				logger().Error(span_ctx, "Pending apply record could not be dropped — SKIPPING marker revocation and balance rollback (boot recovery completes the apply)",
					discardErr,
					ion.Int("prefix_txs", len(successfullyProcessedTxs)),
					ion.String("failed_tx_hash", tx.Hash.Hex()),
					ion.String("topic", TOPIC),
					ion.String("function", "BlockProcessing.ProcessBlockTransactions"),
				)
				cleanupProcessingMarkers(span_ctx, accountsClient, tx.Hash.Hex())
				return fmt.Errorf("block processing failed at transaction %d/%d (hash: %s): %w (pending apply record could not be dropped: %v — rollback skipped)",
					i+1, len(block.Transactions), tx.Hash.Hex(), Process_err, discardErr)
			}
			if revokeErr := DB_OPs.RevokeTxProcessedMarkers(accountsClient, markersToRevoke(successfullyProcessedTxs, tx.Hash.Hex(), Process_err, ownCommit)); revokeErr != nil {
				DB_OPs.UnlockStateApply()
				span.RecordError(revokeErr)
				span.SetAttributes(attribute.String("status", "marker_revocation_failed"))
				if herr := rollbackAbandoned(span_ctx, block.BlockHash, block.BlockNumber, Process_err, revokeErr); herr != nil {
					cleanupProcessingMarkers(span_ctx, accountsClient, tx.Hash.Hex())
					return fmt.Errorf("block processing failed at transaction %d/%d (hash: %s): %w; rollback: %w", i+1, len(block.Transactions), tx.Hash.Hex(), Process_err, herr)
				}
				logger().Error(span_ctx, "Marker revocation failed — SKIPPING balance rollback (applied+marked prefix stays consistent)",
					revokeErr,
					ion.Int("prefix_txs", len(successfullyProcessedTxs)),
					ion.String("failed_tx_hash", tx.Hash.Hex()),
					ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
					ion.String("topic", TOPIC),
					ion.String("function", "BlockProcessing.ProcessBlockTransactions"),
				)
				cleanupProcessingMarkers(span_ctx, accountsClient, tx.Hash.Hex())
				duration := time.Since(startTime).Seconds()
				span.SetAttributes(attribute.Float64("duration", duration))
				return fmt.Errorf("block processing failed at transaction %d/%d (hash: %s): %w (marker revocation also failed: %v — prefix left applied+marked)",
					i+1, len(block.Transactions), tx.Hash.Hex(), Process_err, revokeErr)
			}

			// Restore every snapshotted account. A failed write here leaves
			// revoked markers over a partial restore: block apply halts.
			rollbackError := restoreAfterRevoke(span_ctx, plan, accountsClient, block.BlockHash, block.BlockNumber)
			DB_OPs.UnlockStateApply()
			if rollbackError != nil {
				span.RecordError(rollbackError)
				logger().Error(span_ctx, "Failed to roll back balances after transaction failure — block apply halted",
					rollbackError,
					ion.String("tx_hash", tx.Hash.Hex()),
					ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
					ion.String("topic", TOPIC),
					ion.String("function", "BlockProcessing.ProcessBlockTransactions"),
				)
				for _, txHash := range successfullyProcessedTxs {
					cleanupProcessingMarkers(span_ctx, accountsClient, txHash)
				}
				cleanupProcessingMarkers(span_ctx, accountsClient, tx.Hash.Hex())
				return fmt.Errorf("block processing failed at transaction %d/%d (hash: %s): %w; rollback: %w", i+1, len(block.Transactions), tx.Hash.Hex(), Process_err, rollbackError)
			}

			// Clean up processing markers for all transactions processed so far
			for _, txHash := range successfullyProcessedTxs {
				cleanupProcessingMarkers(span_ctx, accountsClient, txHash)
			}
			cleanupProcessingMarkers(span_ctx, accountsClient, tx.Hash.Hex())

			duration := time.Since(startTime).Seconds()
			span.SetAttributes(attribute.Float64("duration", duration))
			return fmt.Errorf("block processing failed at transaction %d/%d (hash: %s): %w", i+1, len(block.Transactions), tx.Hash.Hex(), Process_err)
		}

		// Track successfully processed transaction. Grouped txs are added
		// when their group is committed.
		if !inGroup {
			successfullyProcessedTxs = append(successfullyProcessedTxs, tx.Hash.Hex())
		}
	}

	phases.mark(phaseTxs)

	// D-67: state-fingerprint verification runs BEFORE the block-processed marker
	// is written, and a mismatch ROLLS BACK this block's applied+marked prefix.
	// The old order wrote the marker first and checked the fingerprint after: a
	// failed check then returned with the block already marked AND its account
	// writes still applied, so the next delivery hit the marker, took the
	// "already processed, skipping" fast path (which does NO fingerprint check),
	// and stored the block unverified — advancing the head past diverged state and
	// bypassing the fail-closed gate. Fail-closed requires verifying first and,
	// on failure, leaving NOTHING marked or applied so a re-delivery re-verifies
	// from a clean state (catch-up then re-applies the block deterministically).
	//
	// rollbackApplied mirrors the in-loop failure path: revoke the per-tx markers
	// FIRST, then restore balances, both under the state-apply lock, so a crash
	// between them fails toward bounded double-apply (repairable) rather than a
	// permanent silent skip. A revoke failure aborts the balance restore, leaving
	// a consistent applied+marked prefix that replay retries.
	rollbackApplied := func(cause error) error {
		DB_OPs.LockStateApply()
		// Read first, so a read error leaves nothing revoked (see the in-loop path).
		plan, planErr := planRollback(originalState, accountsClient)
		if planErr != nil {
			DB_OPs.UnlockStateApply()
			span.RecordError(planErr)
			if herr := rollbackAbandoned(span_ctx, block.BlockHash, block.BlockNumber, cause, planErr); herr != nil {
				return herr
			}
			logger().Error(span_ctx, "post-apply rollback: could not read the accounts it restores — rollback skipped, applied+marked prefix left consistent (replay retries)",
				planErr,
				ion.String("block_hash", block.BlockHash.Hex()),
				ion.String("topic", TOPIC),
				ion.String("function", "BlockProcessing.ProcessBlockTransactions"),
			)
			return fmt.Errorf("rollback skipped, prefix left applied+marked: %w", planErr)
		}
		// Drop the pending apply record before revoking (see the in-loop path).
		if discardErr := DB_OPs.BeginBlockRollback(block.BlockHash); discardErr != nil {
			DB_OPs.UnlockStateApply()
			span.RecordError(discardErr)
			if herr := rollbackAbandoned(span_ctx, block.BlockHash, block.BlockNumber, cause, discardErr); herr != nil {
				return herr
			}
			logger().Error(span_ctx, "post-apply rollback: pending apply record could not be dropped — rollback skipped (boot recovery completes the apply)",
				discardErr,
				ion.String("block_hash", block.BlockHash.Hex()),
				ion.String("topic", TOPIC),
				ion.String("function", "BlockProcessing.ProcessBlockTransactions"),
			)
			return fmt.Errorf("rollback skipped, pending apply record could not be dropped: %w", discardErr)
		}
		if revokeErr := DB_OPs.RevokeTxProcessedMarkers(accountsClient, successfullyProcessedTxs); revokeErr != nil {
			DB_OPs.UnlockStateApply()
			span.RecordError(revokeErr)
			if herr := rollbackAbandoned(span_ctx, block.BlockHash, block.BlockNumber, cause, revokeErr); herr != nil {
				return herr
			}
			logger().Error(span_ctx, "post-apply rollback: marker revocation failed — applied+marked prefix left consistent (replay retries)",
				revokeErr,
				ion.Int("prefix_txs", len(successfullyProcessedTxs)),
				ion.String("block_hash", block.BlockHash.Hex()),
				ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
				ion.String("topic", TOPIC),
				ion.String("function", "BlockProcessing.ProcessBlockTransactions"),
			)
			return fmt.Errorf("rollback skipped, marker revocation failed: %w", revokeErr)
		}
		rbErr := restoreAfterRevoke(span_ctx, plan, accountsClient, block.BlockHash, block.BlockNumber)
		DB_OPs.UnlockStateApply()
		if rbErr != nil {
			span.RecordError(rbErr)
			logger().Error(span_ctx, "post-apply rollback: balance restore failed after revoke — block apply halted",
				rbErr,
				ion.String("block_hash", block.BlockHash.Hex()),
				ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
				ion.String("topic", TOPIC),
				ion.String("function", "BlockProcessing.ProcessBlockTransactions"),
			)
		}
		for _, txHash := range successfullyProcessedTxs {
			cleanupProcessingMarkers(span_ctx, accountsClient, txHash)
		}
		return rbErr
	}

	// Commit the last open group before the state is fingerprinted.
	if ferr := flushGroup(); ferr != nil {
		span.RecordError(ferr)
		span.SetAttributes(attribute.String("status", "group_commit_failed"))
		// Refused before any write: another block's contract transaction is
		// recorded but not fully written. As in the loop above, this block's
		// applied prefix is kept, and applying it again completes both.
		if errors.Is(ferr, DB_OPs.ErrContractApplyPending) {
			for _, txHash := range successfullyProcessedTxs {
				cleanupProcessingMarkers(span_ctx, accountsClient, txHash)
			}
			return fmt.Errorf("block %d: %w", block.BlockNumber, ferr)
		}
		if rerr := refuseIncompleteRollback(span_ctx, block.BlockHash, block.BlockNumber, ferr); rerr != nil {
			logger().Error(span_ctx, "Group commit failed after this block committed contract state — REFUSING incomplete rollback and halting block apply; this node must be resynced",
				rerr, ion.Int64("block_number", int64(block.BlockNumber)),
				ion.String("function", "BlockProcessing.ProcessBlockTransactions"))
			return fmt.Errorf("block %d: %w", block.BlockNumber, rerr)
		}
		if rbErr := rollbackApplied(ferr); rbErr != nil {
			return fmt.Errorf("block %d: %w; rollback: %w", block.BlockNumber, ferr, rbErr)
		}
		return fmt.Errorf("block %d: %w", block.BlockNumber, ferr)
	}
	phases.mark(phaseGroupCommit)

	if execbridge.Enabled() {
		fp, fpStats, fperr := DB_OPs.ComputeAccountStateFingerprintV1WithStats(span_ctx)
		phases.fp, phases.fpComputed = fpStats, true
		phases.mark(phaseFingerprint)
		span.SetAttributes(
			attribute.Int("fingerprint_accounts", fpStats.Accounts),
			attribute.Float64("fingerprint_ms", ms(phases.dur[phaseFingerprint])),
		)
		if fperr != nil {
			if didCommitContractState(block.BlockHash) {
				// Every tx is applied and marked, so nothing is partial: keep the
				// state (contract storage has no undo). Applying the same block
				// again recomputes the fingerprint and stores it (ErrBlockKeptApplied).
				logger().Error(span_ctx, "State fingerprint could not be computed after this block committed contract state — block kept applied and marked; applying it again completes it",
					fperr, ion.Int64("block_number", int64(block.BlockNumber)),
					ion.String("function", "BlockProcessing.ProcessBlockTransactions"))
				return fmt.Errorf("block %d: state-fingerprint compute failed after contract-state commit: %w: %w", block.BlockNumber, ErrBlockKeptApplied, fperr)
			}
			if rbErr := rollbackApplied(fperr); rbErr != nil {
				return fmt.Errorf("block %d: state-fingerprint compute failed (fail closed): %w; rollback: %w", block.BlockNumber, fperr, rbErr)
			}
			return fmt.Errorf("block %d: state-fingerprint compute failed (fail closed): %w", block.BlockNumber, fperr)
		}
		switch {
		case block.StateFingerprint == "":
			// PRODUCER path: stamp our fingerprint so receivers can verify
			// (rollout-safe — unstamped blocks are never compared).
			block.StateFingerprint = fp
		case block.StateFingerprint != fp:
			span.SetAttributes(attribute.String("status", "state_divergence_halt"))
			logger().Error(span_ctx, "STATE DIVERGENCE — post-apply fingerprint does not match block-carried value; rolling back and halting (fail closed, no marker written)",
				fmt.Errorf("state fingerprint mismatch"),
				ion.String("block_hash", block.BlockHash.Hex()),
				ion.Int64("block_number", int64(block.BlockNumber)),
				ion.String("local_fingerprint", fp),
				ion.String("block_fingerprint", block.StateFingerprint),
				ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
				ion.String("topic", TOPIC),
				ion.String("function", "BlockProcessing.ProcessBlockTransactions"),
			)
			// DIAGNOSTIC (state-divergence localization): the fingerprint delta from
			// the parent block can ONLY come from accounts this block touched, so log
			// each affected account's post-apply consensus leaf (the exact fields the
			// fingerprint folds) BEFORE rollback reverts them. Diffing these lines
			// against the producer's values for the same block pinpoints the single
			// divergent account/field. Runs only on the halt path (rare, terminal), so
			// it adds no steady-state cost. affectedAccounts was computed above from
			// this block's senders/receivers/coinbase/zkvm/fee-recipients.
			for addr := range affectedAccounts {
				if adoc, aerr := DB_OPs.GetAccount(accountsClient, addr); aerr == nil && adoc != nil {
					logger().Error(span_ctx, "STATE DIVERGENCE affected-account leaf (pre-rollback)",
						fmt.Errorf("divergence leaf dump"),
						ion.Int64("block_number", int64(block.BlockNumber)),
						ion.String("address", addr.Hex()),
						ion.String("balance_wei", adoc.Balance),
						ion.Uint64("tx_nonce", adoc.TxNonce),
						ion.Uint64("tx_count_sent", adoc.TxCountSent),
						ion.Uint64("art_nonce", adoc.Nonce),
						ion.String("function", "BlockProcessing.ProcessBlockTransactions"),
					)
				} else {
					logger().Error(span_ctx, "STATE DIVERGENCE affected-account leaf (pre-rollback): account absent/unreadable",
						fmt.Errorf("divergence leaf dump"),
						ion.Int64("block_number", int64(block.BlockNumber)),
						ion.String("address", addr.Hex()),
						ion.String("function", "BlockProcessing.ProcessBlockTransactions"),
					)
				}
			}
			if rerr := refuseIncompleteRollback(span_ctx, block.BlockHash, block.BlockNumber, fmt.Errorf("state fingerprint mismatch")); rerr != nil {
				logger().Error(span_ctx, "State divergence in a block that committed contract state — REFUSING incomplete rollback and halting block apply; this node must be resynced",
					rerr, ion.Int64("block_number", int64(block.BlockNumber)),
					ion.String("function", "BlockProcessing.ProcessBlockTransactions"))
				return fmt.Errorf("block %d: state divergence — local fingerprint %s != block-carried %s: %w", block.BlockNumber, fp, block.StateFingerprint, rerr)
			}
			if rbErr := rollbackApplied(fmt.Errorf("state fingerprint mismatch")); rbErr != nil {
				return fmt.Errorf("block %d: state divergence — local fingerprint %s != block-carried %s (halting, fail closed); rollback: %w", block.BlockNumber, fp, block.StateFingerprint, rbErr)
			}
			return fmt.Errorf("block %d: state divergence — local fingerprint %s != block-carried %s (halting, fail closed)", block.BlockNumber, fp, block.StateFingerprint)
		}
	}

	// D-858 store seam: persist the block INSIDE the apply scope, AFTER the
	// state-fingerprint check and BEFORE the block-processed marker, so a store
	// failure reuses the SAME fail-closed rollback (rollbackApplied) as a
	// fingerprint mismatch. Ordering is load-bearing: storing before the marker
	// means a store failure leaves NO marker and NO applied state (rollbackApplied
	// revokes the per-tx markers and restores balances / tx_nonce / tx_count_sent /
	// coinbase / zkvm / fee-recipient credits), and a re-delivery re-verifies from a
	// clean state — exactly the D-67 discipline extended to the store step. This is
	// the block-858 fix: a second duplicate-height candidate whose txs applied and
	// then failed StoreZKBlock (uq_txn_block_index 23505) is now fully reverted
	// instead of leaving the sequencer's account state advanced past the fleet.
	// Blocks with different hashes apply in parallel, so another block may
	// have halted apply while this one ran. Nothing is stored or marked on top
	// of a halted node's state; the node is rebuilt anyway.
	if reason, herr := ApplyHaltReason(); herr != nil {
		return fmt.Errorf("block %d: %w (fail closed, not stored)", block.BlockNumber, herr)
	} else if reason != "" {
		return fmt.Errorf("block %d: %w (%s); not stored", block.BlockNumber, ErrApplyHalted, reason)
	}

	if store != nil {
		// NOTE (review S1): an earlier version sampled OutboxMaxID() here and
		// PurgeOutboxAfter() on failure to drop the projection the failed store
		// enqueued. That was removed: the apply lock is per-block-hash, so two blocks
		// can apply concurrently, and an unscoped "DELETE id > sampled" would
		// collaterally delete a CONCURRENT writer's just-enqueued entries. The dropped
		// entry is harmless without the purge — it retries against the same permanent
		// uq_txn_block_index conflict, exhausts its attempts, and is skipped. A
		// block-scoped purge is a possible future refinement.
		if serr := store(); serr != nil {
			span.RecordError(serr)
			// D-858 review B2: the rollback-vs-refuse decision lives in decideStoreFailure
			// (below) so it can be unit-tested without a live DB (review B8). It returns
			// whether a rollback was actually performed so the two distinct operator
			// signals below stay accurate.
			err, rolledBack := decideStoreFailure(span_ctx, block.BlockHash, block.BlockNumber, serr, func() error { return rollbackApplied(serr) })
			if !rolledBack {
				span.SetAttributes(attribute.String("status", "store_failed_contract_no_rollback"))
				logger().Error(span_ctx, "STORE FAILED after committing contract state — REFUSING incomplete rollback (contract storage has no undo); failing closed. This node may be diverged and MUST resync from the canonical chain.",
					serr,
					ion.String("block_hash", block.BlockHash.Hex()),
					ion.Int64("block_number", int64(block.BlockNumber)),
					ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
					ion.String("topic", TOPIC),
					ion.String("function", "BlockProcessing.ProcessBlockTransactions"),
				)
				return err
			}
			span.SetAttributes(attribute.String("status", "store_failed_rollback"))
			logger().Error(span_ctx, "STORE FAILED after apply — rolling back applied prefix (fail closed, no marker written)",
				serr,
				ion.String("block_hash", block.BlockHash.Hex()),
				ion.Int64("block_number", int64(block.BlockNumber)),
				ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
				ion.String("topic", TOPIC),
				ion.String("function", "BlockProcessing.ProcessBlockTransactions"),
			)
			return err
		}
		phases.mark(phaseStore)
	}

	// tx_processed markers are committed atomically with each tx's
	// balances inside the loop rather than in a single block-end batch. A
	// block-end batch would write 2×txs+1 entries in ONE ExecAll, exceeding
	// immudb's 1024-entry transaction cap on any block with >511 transactions.
	// Per-tx commits are ≤5 entries each — the cap is
	// unreachable by construction.
	//
	// The block marker is a fast-path replay hint only (the per-tx markers
	// carry the exactly-once guarantee), so its failure must NOT roll back the
	// block's already-committed, already-marked transactions.
	if len(successfullyProcessedTxs) > 0 {
		if err := DB_OPs.WriteBlockProcessedMarker(accountsClient, block.BlockHash.Hex()); err != nil {
			span.RecordError(err)
			logger().Warn(span_ctx, "Block marker write failed (non-fatal: per-tx markers carry the replay guarantee)",
				ion.String("block_hash", block.BlockHash.Hex()),
				ion.String("error", err.Error()),
				ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
				ion.String("topic", TOPIC),
				ion.String("function", "BlockProcessing.ProcessBlockTransactions"),
			)
		}
		// tx_processing advisory cleanups (defaultdb, transient — unchanged home).
		for _, txHash := range successfullyProcessedTxs {
			cleanupProcessingMarkers(span_ctx, accountsClient, txHash)
		}
		span.SetAttributes(attribute.Int("atomically_committed_transactions", len(successfullyProcessedTxs)))
	}
	phases.mark(phaseBlockMarker)
	applyOutcome = "success"
	// The block is applied, stored and marked: raise jmdn_block_height (an
	// atomic max; concurrent applies of other heights cannot lower it).
	metrics.NoteBlockHeight(block.BlockNumber)

	duration := time.Since(startTime).Seconds()
	span.SetAttributes(
		attribute.Float64("duration", duration),
		attribute.String("status", "success"),
		attribute.Int("processed_transactions", len(successfullyProcessedTxs)),
	)
	logger().Info(span_ctx, "Block processed successfully",
		ion.String("block_hash", block.BlockHash.Hex()),
		ion.Int64("block_number", int64(block.BlockNumber)),
		ion.Int("processed_transactions", len(successfullyProcessedTxs)),
		ion.Float64("duration", duration),
		ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
		ion.String("topic", TOPIC),
		ion.String("function", "BlockProcessing.ProcessBlockTransactions"),
	)

	// Advance the accounts-applied anchor (accountsdb). Runs AFTER the atomic
	// marker commit — the block's effects are proven applied at this point. This
	// applies to zero-tx blocks too (nothing to apply still counts as applied).
	advanceAppliedAnchor(span_ctx, accountsClient, block.BlockNumber)

	return nil
}

// advanceAppliedAnchor advances the accounts-applied anchor via the contiguity
// rule (DB_OPs.NextLiveAnchor): only block == anchor+1 moves it. Gaps are left
// for reconciliation to fill and advance past.
//
// Errors are logged and swallowed BY DESIGN: a lagging anchor is safe
// (reconciliation re-covers the range; tx_processed markers prevent
// double-apply), but failing block processing over an anchor write would not be.
func advanceAppliedAnchor(span_ctx context.Context, accountsClient *config.PooledConnection, blockNumber uint64) {
	anchor, advanced, err := DB_OPs.AdvanceAppliedAnchorContiguous(accountsClient, blockNumber)
	if err != nil {
		logger().Warn(span_ctx, "Applied-anchor advance failed (safe: anchor lags, recon will catch up)",
			ion.Uint64("block_number", blockNumber),
			ion.String("error", err.Error()),
			ion.String("topic", TOPIC),
			ion.String("function", "BlockProcessing.advanceAppliedAnchor"),
		)
		return
	}
	if advanced {
		logger().Debug(span_ctx, "Applied anchor advanced (live, contiguous)",
			ion.Uint64("anchor", anchor),
			ion.String("topic", TOPIC),
			ion.String("function", "BlockProcessing.advanceAppliedAnchor"),
		)
	}
}

// cleanupProcessingMarkers removes temporary processing markers
func cleanupProcessingMarkers(span_ctx context.Context, accountsClient *config.PooledConnection, txHash string) {
	processingKey := fmt.Sprintf("tx_processing:%s", txHash)
	if exists, _ := DB_OPs.Exists(accountsClient, processingKey); exists {
		if err := DB_OPs.Create(accountsClient, processingKey, int64(-1)); err != nil {
			logger().Warn(span_ctx, "Failed to clean up processing marker",
				ion.String("tx_hash", txHash),
				ion.String("error", err.Error()),
				ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
				ion.String("topic", TOPIC),
				ion.String("function", "BlockProcessing.cleanupProcessingMarkers"),
			)
		}
	}

	// Also clean up the transaction lock
	cleanupTransactionLock(txHash)
}

// processTransaction handles a single transaction's balance updates.
//
// With group == nil the tx takes its own locks and commits on its own
// (ApplyTxAtomic). With a group, the caller already holds LockStateApply, the
// tx's effects are staged on the group's stage, its hash is appended to
// group.hashes, and the caller commits the group. A contract tx must not be
// passed with a group.
func processTransaction(span_ctx context.Context, tx config.Transaction, coinbaseAddr common.Address, zkvmAddr common.Address, feeRecipients []config.FeeRecipient, accountsClient *config.PooledConnection, blockTimestamp int64, blockNumber uint64, blockHash common.Hash, txIndex int, accountNonces map[common.Address]uint64, group *applyGroup) error {
	// Record trace span and close it
	txSpanCtx, txSpan := logger().Tracer("BlockProcessing").Start(span_ctx, "BlockProcessing.processTransaction")
	defer txSpan.End()

	txStartTime := time.Now().UTC()
	txSpan.SetAttributes(
		attribute.String("tx_hash", tx.Hash.Hex()),
		attribute.String("from", tx.From.Hex()),
		attribute.String("to", addrPtrHex(tx.To)), // B7: nil for contract creation
		attribute.String("coinbase", coinbaseAddr.Hex()),
		attribute.String("zkvm", zkvmAddr.Hex()),
	)

	// Confirm the DB connection. Post-ImmuDB migration a nil accountsClient is the
	// INTENDED value — both callers (blockPropagation.go, broadcast.go) pass nil and
	// every DB_OPs.*(accountsClient, ...) call resolves the process-wide ThebeDB
	// handle via getHandle(nil). The old `accountsClient == nil` hard-reject was a
	// stale ImmuDB-era check that failed every block. EnsureDBConnection (which
	// validates the global handle) is the correct availability gate.
	err := DB_OPs.EnsureDBConnection(accountsClient)
	if err != nil {
		txSpan.RecordError(err)
		txSpan.SetAttributes(attribute.String("status", "db_connection_failed"))
		duration := time.Since(txStartTime).Seconds()
		txSpan.SetAttributes(attribute.Float64("duration", duration))
		logger().Error(txSpanCtx, "Failed to establish database connection",
			err,
			ion.String("tx_hash", tx.Hash.Hex()),
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("topic", TOPIC),
			ion.String("function", "BlockProcessing.processTransaction"),
		)
		return fmt.Errorf("failed to establish database connection: %w", err)
	}

	logger().Debug(txSpanCtx, "Database connection check successful",
		ion.String("tx_hash", tx.Hash.Hex()),
		ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
		ion.String("topic", TOPIC),
		ion.String("function", "BlockProcessing.processTransaction"),
	)

	// Check if transaction was already processed (from previous blocks).
	// In a group the caller's LockStateApply already serializes this tx with
	// every other apply path, and taking the per-tx lock while holding it
	// would invert the lock order used below (per-tx lock, then
	// LockStateApply) and could deadlock with a concurrent apply of this tx.
	if group == nil {
		txLock := getTransactionLock(tx.Hash.String())
		txLock.Lock()
		defer func() {
			txLock.Unlock()
			cleanupTransactionLock(tx.Hash.String()) // Always clean up the lock
		}()
	}

	// First check with a preliminary key that shows we've started processing
	txProcessingKey := fmt.Sprintf("tx_processing:%s", tx.Hash)

	// Serialize this transaction's marker check → stage reads → atomic commit
	// with the reconciliation applier (DB_OPs.ApplyBlockRecon). Both writers
	// run read→modify→commit cycles on account documents; the shared lock
	// makes each cycle atomic with respect to the other, so an effect can
	// never be applied by both paths and neither can build on a base the
	// other is mid-way through changing.
	if group == nil {
		DB_OPs.LockStateApply()
		defer DB_OPs.UnlockStateApply()
	}

	// Check if already completed. Dual-read value-aware guard (accountsdb
	// authoritative incl. -1 revocations, defaultdb legacy). Defense-in-depth
	// re-check under the tx lock — the block-level prefilter can be stale if a
	// concurrent path (PoTS replay) applied this tx after the prefilter ran.
	processed, err := DB_OPs.IsMarkerApplied(accountsClient, DB_OPs.TxProcessedKey(tx.Hash.String()))
	if err != nil {
		// Fail closed (audit STO-11): a marker read error under the tx lock
		// cannot be treated as "not processed" — that re-applies on a storage
		// blip → double credit. Fail the tx (and thus the whole block).
		return fmt.Errorf("tx-processed marker read failed (fail closed): %w", err)
	}
	if processed {
		txSpan.SetAttributes(attribute.String("status", "already_processed"))
		duration := time.Since(txStartTime).Seconds()
		txSpan.SetAttributes(attribute.Float64("duration", duration))
		logger().Info(txSpanCtx, "Transaction already processed in previous block, skipping",
			ion.String("tx_hash", tx.Hash.Hex()),
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("topic", TOPIC),
			ion.String("function", "BlockProcessing.processTransaction"),
		)
		return nil
	}

	// Check if we're currently processing this transaction
	processing, err := DB_OPs.Exists(accountsClient, txProcessingKey)
	if err == nil && processing {
		// Get the timestamp to check if this is a stale marker
		valueBytes, getErr := DB_OPs.Read(accountsClient, txProcessingKey)
		if getErr == nil {
			// If processing marker is older than 5 minutes, consider it stale
			var timestamp int64
			if err := json.Unmarshal(valueBytes, &timestamp); err == nil {
				if time.Now().UTC().Unix()-timestamp > 300 {
					txSpan.SetAttributes(attribute.String("processing_marker_status", "stale"), attribute.Int64("stale_timestamp", timestamp))
					logger().Warn(txSpanCtx, "Found stale processing marker, continuing with transaction",
						ion.String("tx_hash", tx.Hash.Hex()),
						ion.Int64("stale_timestamp", timestamp),
						ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
						ion.String("topic", TOPIC),
						ion.String("function", "BlockProcessing.processTransaction"),
					)
				} else {
					txSpan.SetAttributes(attribute.String("processing_marker_status", "active"))
					logger().Warn(txSpanCtx, "Transaction is already being processed, possible duplicate",
						ion.String("tx_hash", tx.Hash.Hex()),
						ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
						ion.String("topic", TOPIC),
						ion.String("function", "BlockProcessing.processTransaction"),
					)
					// We have the lock, so continue processing anyway as previous attempt might have failed
				}
			}
		}
	}

	// Mark transaction as being processed
	if err := DB_OPs.Create(accountsClient, txProcessingKey, time.Now().UTC().Unix()); err != nil {
		logger().Warn(txSpanCtx, "Failed to mark transaction as processing",
			ion.String("tx_hash", tx.Hash.Hex()),
			ion.String("error", err.Error()),
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("topic", TOPIC),
			ion.String("function", "BlockProcessing.processTransaction"),
		)
		// Continue processing since this is just a precaution
	}

	// Contract transaction: route to the EVM apply path (deterministic execute →
	// value/gas fold → atomic commit). Active only when a real executor is
	// registered (cfg.Contracts.Enabled); otherwise the seam's no-op returns
	// IsContractTx=false and control falls through to the value-transfer path
	// below (non-breaking). Runs under the LockStateApply held above.
	if execbridge.Enabled() && execbridge.Get().IsContractTx(&tx) {
		if group != nil {
			cleanupProcessingMarkers(txSpanCtx, accountsClient, tx.Hash.String())
			return fmt.Errorf("contract tx %s cannot be applied in a group", tx.Hash.Hex())
		}
		return applyContractTx(txSpanCtx, tx, coinbaseAddr, zkvmAddr, feeRecipients, accountsClient, blockNumber, blockHash, txIndex, blockTimestamp, accountNonces)
	}

	// Store original state for rollback if needed
	originalState := make(map[common.Address]AccountSnapshot)
	affectedDIDs := []common.Address{*tx.From, coinbaseAddr, zkvmAddr}
	if tx.To != nil { // nil for contract deployments — no recipient account
		affectedDIDs = append(affectedDIDs, *tx.To)
	}

	for _, did := range affectedDIDs {
		doc, err := DB_OPs.GetAccount(accountsClient, did)
		if err == nil {
			originalState[did] = accountSnapshotOf(doc)
		} else if DB_OPs.IsNotFound(err) {
			originalState[did] = AccountSnapshot{Balance: "0", Absent: true}
		} else {
			txSpan.RecordError(err)
			txSpan.SetAttributes(attribute.String("status", "balance_retrieval_failed"), attribute.String("failed_account", did.Hex()))
			cleanupProcessingMarkers(txSpanCtx, accountsClient, tx.Hash.String())
			duration := time.Since(txStartTime).Seconds()
			txSpan.SetAttributes(attribute.Float64("duration", duration))
			logger().Error(txSpanCtx, "Failed to retrieve original balance",
				err,
				ion.String("tx_hash", tx.Hash.Hex()),
				ion.String("account", did.Hex()),
				ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
				ion.String("topic", TOPIC),
				ion.String("function", "BlockProcessing.processTransaction"),
			)
			return fmt.Errorf("failed to retrieve original balance for %s: %w", did.Hex(), err)
		}
	}

	// Parse the transaction values
	var parsedTx *config.ParsedZKTransaction
	parsedTx, err = parseTransaction(tx)
	if err != nil {
		txSpan.RecordError(err)
		txSpan.SetAttributes(attribute.String("status", "parse_failed"))
		cleanupProcessingMarkers(txSpanCtx, accountsClient, tx.Hash.String())
		duration := time.Since(txStartTime).Seconds()
		txSpan.SetAttributes(attribute.Float64("duration", duration))
		logger().Error(txSpanCtx, "Failed to parse transaction",
			err,
			ion.String("tx_hash", tx.Hash.Hex()),
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("topic", TOPIC),
			ion.String("function", "BlockProcessing.processTransaction"),
		)
		return fmt.Errorf("failed to parse transaction: %w", err)
	}

	// Gas fee via config.GasFee — the SINGLE source of truth, shared with
	// validation (Security/security_cache.go) and reconciliation
	// (DB_OPs/account_recon.go). config/gasfee.go's header records that these
	// paths drifted once before and corrupted balances on every reconciliation
	// of an EIP-1559 transaction; it closes with "Do not fork this logic again".
	//
	// This used to re-derive the same product inline as
	// big.NewInt(int64(tx.GasLimit)) * parsedTx.EffectiveGasFee. It agreed with
	// config.GasFee for all realistic inputs — same FallbackTxGasLimit (21000),
	// same EffectiveGasPrice — but the uint64→int64 conversion made a GasLimit
	// >= 2^63 produce a NEGATIVE fee, which credits the sender and debits the
	// fee recipients. Validation computes the correct (huge) cost with
	// config.GasFee and rejects such a transaction for insufficient funds, so it
	// was not reachable, but the two expressions disagreed and only one was
	// right. GasFee applies the same zero-GasLimit fallback internally.
	gasFeeToDeduct := config.GasFee(tx.Type, tx.GasLimit, tx.GasPrice, tx.MaxFee, tx.MaxPriorityFee)

	// Transaction value should remain in Wei for balance calculations
	// parsedTx.ValueBig is already in Wei, no conversion needed

	// Calculate total amount to deduct from sender (amount + gas fee)
	totalDeduction := new(big.Int).Add(parsedTx.ValueBig, gasFeeToDeduct)
	// Split the gas fee: floor(half) to the ZKVM, the coinbase-side share
	// distributed by config.SplitFee — a single credit to the coinbase address
	// when feeRecipients is empty (unchanged behavior), or weighted across the
	// recipients when set. coinbaseGasFee is the summed coinbase-side total, kept
	// for the trace attribute below.
	zkvmGasFee, coinbaseCredits := config.SplitFee(gasFeeToDeduct, coinbaseAddr, feeRecipients)
	coinbaseGasFee := new(big.Int)
	for _, c := range coinbaseCredits {
		coinbaseGasFee.Add(coinbaseGasFee, c.Amount)
	}

	txSpan.SetAttributes(
		attribute.String("value", parsedTx.ValueBig.String()),
		attribute.String("gas_limit", strconv.FormatUint(config.EffectiveGasLimit(tx.GasLimit), 10)),
		attribute.String("gas_fee", gasFeeToDeduct.String()),
		attribute.String("total_deduction", totalDeduction.String()),
		attribute.String("coinbase_gas_fee", coinbaseGasFee.String()),
		attribute.String("zkvm_gas_fee", zkvmGasFee.String()),
	)

	logger().Info(txSpanCtx, "Transaction Amount Calculated",
		ion.String("tx_hash", tx.Hash.Hex()),
		ion.String("from", tx.From.Hex()),
		ion.String("to", addrPtrHex(tx.To)), // B7: nil for contract creation
		ion.String("value", parsedTx.ValueBig.String()),
		ion.String("gas_limit", strconv.FormatUint(config.EffectiveGasLimit(tx.GasLimit), 10)),
		ion.String("gas_fee", gasFeeToDeduct.String()),
		ion.String("total_deduction", totalDeduction.String()),
		ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
		ion.String("topic", TOPIC),
		ion.String("function", "BlockProcessing.processTransaction"),
	)

	// The tx's stage: its own, or the group's shared one. Existence checks go
	// through it so an account created or funded by an earlier tx of the
	// group (staged, not stored yet) is seen as existing.
	var stage *txStage
	if group != nil {
		stage = group.stage
	} else {
		stage = newTxStage(accountsClient)
	}

	// Check if sender exists before attempting deduction
	senderExists, _ := stage.exists(tx.From)
	txSpan.SetAttributes(attribute.Bool("sender_exists", senderExists))
	if !senderExists {
		txSpan.RecordError(errors.New("sender DID does not exist"))
		txSpan.SetAttributes(attribute.String("status", "sender_not_found"))
		cleanupProcessingMarkers(txSpanCtx, accountsClient, tx.Hash.String())
		duration := time.Since(txStartTime).Seconds()
		txSpan.SetAttributes(attribute.Float64("duration", duration))
		logger().Error(txSpanCtx, "Sender DID does not exist",
			errors.New("sender DID does not exist"),
			ion.String("tx_hash", tx.Hash.Hex()),
			ion.String("from", tx.From.Hex()),
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("topic", TOPIC),
			ion.String("function", "BlockProcessing.processTransaction"),
		)
		return fmt.Errorf("sender DID %s does not exist", tx.From)
	}

	// Check if recipient exists. A missing recipient is CREATED IN-STAGE below —
	// but ONLY from the block-carried identity (canonical ART nonce stamped by
	// the sequencer). There is deliberately NO local-mint fallback: per-node
	// GenerateARTNonce at apply gave the same account a different identity on
	// every node, which broke the Fastsync AccountSync diff fleet-wide.
	// This existence check now GATES A WRITE (the in-stage create below), so its
	// error can no longer be discarded: a transient read failure here, after the
	// snapshot loop's read succeeded, would stage a zero-balance document over a
	// real account. Refuse the tx instead (fail-closed; catch-up re-applies).
	recipientExists, existErr := stage.exists(tx.To)
	if existErr != nil {
		txSpan.RecordError(existErr)
		txSpan.SetAttributes(attribute.String("status", "recipient_existence_check_failed"))
		cleanupProcessingMarkers(txSpanCtx, accountsClient, tx.Hash.String())
		return fmt.Errorf("cannot determine whether recipient %s exists (refusing to create): %w", tx.To, existErr)
	}
	txSpan.SetAttributes(attribute.Bool("recipient_exists", recipientExists))
	carriedNonce, hasCarriedNonce := uint64(0), false
	if tx.To != nil {
		carriedNonce, hasCarriedNonce = accountNonces[*tx.To]
	}
	// A carried 0 is the "no identity" sentinel, never a canonical value (a fixed
	// sequencer assigns real ordinals for zero-stored accounts). Treat it as
	// absent so creation stays fail-closed rather than minting a 0-keyed account
	// from a pre-fix sequencer's block.
	if hasCarriedNonce && carriedNonce == 0 {
		hasCarriedNonce = false
	}
	if !recipientExists && (!CreateMissingAccounts || !hasCarriedNonce) {
		txSpan.RecordError(errors.New("recipient DID does not exist"))
		txSpan.SetAttributes(attribute.String("status", "recipient_not_found"))
		cleanupProcessingMarkers(txSpanCtx, accountsClient, tx.Hash.String())
		duration := time.Since(txStartTime).Seconds()
		txSpan.SetAttributes(attribute.Float64("duration", duration))
		logger().Error(txSpanCtx, "Recipient DID does not exist (no block-carried identity to create it from)",
			errors.New("recipient DID does not exist"),
			ion.String("tx_hash", tx.Hash.Hex()),
			ion.String("to", addrPtrHex(tx.To)), // B7: nil for contract creation
			ion.Bool("create_missing_accounts", CreateMissingAccounts),
			ion.Bool("block_carried_nonce", hasCarriedNonce),
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("topic", TOPIC),
			ion.String("function", "BlockProcessing.processTransaction"),
		)
		return fmt.Errorf("recipient DID %s does not exist and no block-carried identity is available to create it", tx.To)
	}

	// All account mutations for this tx are STAGED in memory and committed by
	// ApplyTxAtomic below: accounts first (raw authoritative batch), the
	// tx_processed marker LAST. On ThebeDB this is two writes, not one atomic
	// transaction — a crash between them re-applies the tx on replay (marker
	// absent → not skipped), a bounded double-apply for ONE tx's accounts.
	// The single-ExecAll atomicity of the ImmuDB era returns with the ThebeDB
	// builder-2PC task (see docs/RECONCILE-thebe-sc.md follow-ups).
	// (stage was set up above, before the existence checks.)

	// Create the missing recipient IN-STAGE from the block-carried identity.
	// Every field is derived from the block (nonce, timestamps) or the address
	// (DID), so all nodes construct the byte-identical account document — the
	// credit in addToRecipient then lands on this staged doc and the whole tx
	// commits atomically via ApplyTxAtomic.
	if !recipientExists && CreateMissingAccounts && hasCarriedNonce {
		ts := blockTimestamp * int64(time.Second)
		stage.put(&DB_OPs.Account{
			Nonce:       carriedNonce,
			DIDAddress:  "did:jmdt:metamask:" + tx.To.Hex(),
			Address:     *tx.To,
			Balance:     "0",
			TxNonce:     0,
			TxCountSent: 0,
			AccountType: "user",
			CreatedAt:   ts,
			UpdatedAt:   ts,
		})
		logger().Info(txSpanCtx, "Created recipient account from block-carried identity",
			ion.String("to", tx.To.Hex()),
			ion.Uint64("art_nonce", carriedNonce),
			ion.String("tx_hash", tx.Hash.Hex()),
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("topic", TOPIC),
			ion.String("function", "BlockProcessing.processTransaction"),
		)
	}

	// ADOPT: the sequencer's carried nonce is canonical for accounts it names.
	// A stored account holding a DIFFERENT value (historical per-node mint, or a
	// sync gap filled locally) converges to the sequencer's value here — nonce
	// only, never balances or tx counters. No-op once the fleet is consistent.
	adoptCarriedNonce(txSpanCtx, stage, tx.From, accountNonces)
	if recipientExists {
		adoptCarriedNonce(txSpanCtx, stage, tx.To, accountNonces)
	}

	// 1. Deduct from sender
	if err := deductFromSender(txSpanCtx, &tx, totalDeduction.String(), stage, blockTimestamp); err != nil {
		txSpan.RecordError(err)
		txSpan.SetAttributes(attribute.String("status", "deduction_failed"), attribute.String("failed_step", "deduct_from_sender"))
		cleanupProcessingMarkers(txSpanCtx, accountsClient, tx.Hash.String())
		duration := time.Since(txStartTime).Seconds()
		txSpan.SetAttributes(attribute.Float64("duration", duration))
		logger().Error(txSpanCtx, "Failed to deduct from sender",
			err,
			ion.String("tx_hash", tx.Hash.Hex()),
			ion.String("from", tx.From.Hex()),
			ion.String("amount", totalDeduction.String()),
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("topic", TOPIC),
			ion.String("function", "BlockProcessing.processTransaction"),
		)
		return categorizeDeductionError(err)
	}

	txSpan.SetAttributes(attribute.String("deduction_step", "completed"))

	// 2. Add amount to recipient
	if err := addToRecipient(txSpanCtx, *tx.To, parsedTx.ValueBig.String(), stage, blockTimestamp); err != nil {
		// Remove nested rollback logic: parent loop will handle full block rollback (planRollback / restoreAfterRevoke)
		txSpan.RecordError(err)
		txSpan.SetAttributes(attribute.String("status", "recipient_add_failed"), attribute.String("failed_step", "add_to_recipient"))

		cleanupProcessingMarkers(txSpanCtx, accountsClient, tx.Hash.String())
		duration := time.Since(txStartTime).Seconds()
		txSpan.SetAttributes(attribute.Float64("duration", duration))
		return fmt.Errorf("failed to add to recipient: %w", err)
	}

	txSpan.SetAttributes(attribute.String("recipient_add_step", "completed"))

	// A buddy reward-split recipient may be a never-funded address (it earns
	// rewards without ever having transacted), so — exactly like a first-time tx
	// receiver above — create it IN-STAGE from its block-carried ART identity
	// before the credit lands, or addToRecipient fails "account must exist before
	// transfer". Determinism: the identity comes from block.AccountNonces (stamped
	// for FeeRecipients in EnrichBlockAccountNonces), so every node builds the
	// byte-identical account document. Guards, in order:
	//   - already staged, by this tx or an earlier tx of its group (e.g. the
	//     recipient is also a receiver, already created AND credited) → skip,
	//     never re-put a zero balance over a running one (silent-corruption guard);
	//   - accountExists separates not-found from a transient DB error → fail-closed
	//     on error rather than staging a zero doc over a real account;
	//   - no carried identity (0 sentinel or absent) → fail-closed, mirroring the
	//     receiver path — the block cannot deterministically create the account.
	// No-op for the default single-coinbase credit: the coinbase/system address
	// already exists, so this stays byte-identical to the pre-reward-split path.
	for _, c := range coinbaseCredits {
		addr := c.Addr
		exists, existErr := stage.exists(&addr)
		if existErr != nil {
			txSpan.RecordError(existErr)
			txSpan.SetAttributes(attribute.String("status", "reward_recipient_existence_check_failed"))
			cleanupProcessingMarkers(txSpanCtx, accountsClient, tx.Hash.String())
			return fmt.Errorf("cannot determine whether reward recipient %s exists (refusing to create): %w", addr.Hex(), existErr)
		}
		if exists {
			continue
		}
		cn, hasCN := accountNonces[addr]
		if !CreateMissingAccounts || !hasCN || cn == 0 {
			txSpan.RecordError(errors.New("reward recipient does not exist"))
			txSpan.SetAttributes(attribute.String("status", "reward_recipient_not_found"))
			cleanupProcessingMarkers(txSpanCtx, accountsClient, tx.Hash.String())
			logger().Error(txSpanCtx, "Reward recipient does not exist (no block-carried identity to create it from)",
				errors.New("reward recipient does not exist"),
				ion.String("tx_hash", tx.Hash.Hex()),
				ion.String("reward_recipient", addr.Hex()),
				ion.Bool("create_missing_accounts", CreateMissingAccounts),
				ion.Bool("block_carried_nonce", hasCN && cn != 0),
				ion.String("topic", TOPIC),
				ion.String("function", "BlockProcessing.processTransaction"),
			)
			return fmt.Errorf("reward recipient %s does not exist and no block-carried identity is available to create it", addr.Hex())
		}
		ts := blockTimestamp * int64(time.Second)
		stage.put(&DB_OPs.Account{
			Nonce:       cn,
			DIDAddress:  "did:jmdt:metamask:" + addr.Hex(),
			Address:     addr,
			Balance:     "0",
			TxNonce:     0,
			TxCountSent: 0,
			AccountType: "user",
			CreatedAt:   ts,
			UpdatedAt:   ts,
		})
		logger().Info(txSpanCtx, "Created reward recipient account from block-carried identity",
			ion.String("reward_recipient", addr.Hex()),
			ion.Uint64("art_nonce", cn),
			ion.String("tx_hash", tx.Hash.Hex()),
			ion.String("topic", TOPIC),
			ion.String("function", "BlockProcessing.processTransaction"),
		)
	}

	// 3. Credit the coinbase-side gas fee (one recipient by default, or the
	// weighted set when the block carries FeeRecipients), then the ZKVM.
	for _, c := range coinbaseCredits {
		if err := addToRecipient(txSpanCtx, c.Addr, c.Amount.String(), stage, blockTimestamp); err != nil {
			// Parent loop handles full block rollback (planRollback / restoreAfterRevoke).
			txSpan.RecordError(err)
			txSpan.SetAttributes(attribute.String("status", "coinbase_gas_fee_failed"), attribute.String("failed_step", "add_to_coinbase"))
			cleanupProcessingMarkers(txSpanCtx, accountsClient, tx.Hash.String())
			duration := time.Since(txStartTime).Seconds()
			txSpan.SetAttributes(attribute.Float64("duration", duration))
			return fmt.Errorf("failed to add gas fee to coinbase recipient %s: %w", c.Addr.Hex(), err)
		}
	}

	txSpan.SetAttributes(attribute.String("coinbase_gas_fee_step", "completed"))

	if err := addToRecipient(txSpanCtx, zkvmAddr, zkvmGasFee.String(), stage, blockTimestamp); err != nil {
		// Remove nested rollback logic: parent loop will handle full block rollback (planRollback / restoreAfterRevoke)
		txSpan.RecordError(err)
		txSpan.SetAttributes(attribute.String("status", "zkvm_gas_fee_failed"), attribute.String("failed_step", "add_to_zkvm"))
		cleanupProcessingMarkers(txSpanCtx, accountsClient, tx.Hash.String())
		duration := time.Since(txStartTime).Seconds()
		txSpan.SetAttributes(attribute.Float64("duration", duration))
		return fmt.Errorf("failed to add gas fee to ZKVM: %w", err)
	}

	txSpan.SetAttributes(attribute.String("zkvm_gas_fee_step", "completed"))

	// In a group the caller commits the shared stage with every tx's marker.
	if group != nil {
		group.hashes = append(group.hashes, tx.Hash.String())
		cleanupProcessingMarkers(txSpanCtx, accountsClient, tx.Hash.String())
		duration := time.Since(txStartTime).Seconds()
		txSpan.SetAttributes(attribute.Float64("duration", duration), attribute.String("status", "staged"))
		logger().Debug(txSpanCtx, "Transaction staged for group commit",
			ion.String("tx_hash", tx.Hash.Hex()),
			ion.Int("group_txs", len(group.hashes)),
			ion.String("topic", TOPIC),
			ion.String("function", "BlockProcessing.processTransaction"),
		)
		return nil
	}

	// Commit the tx's staged effect: accounts first (raw authoritative batch),
	// then the tx_processed marker LAST.
	//
	// Account writes and the marker are separate store commits; ApplyTxAtomic
	// brackets them with a redo record that boot recovery rolls forward, so a
	// crash between them cannot re-apply the tx on a mutated base. Returning
	// an error on failure is still mandatory so the block rolls back.
	if err := DB_OPs.ApplyTxAtomic(accountsClient, stage.staged(), tx.Hash.String(), time.Now().UTC().Unix()); err != nil {
		txSpan.RecordError(err)
		txSpan.SetAttributes(attribute.String("status", "atomic_commit_failed"))
		cleanupProcessingMarkers(txSpanCtx, accountsClient, tx.Hash.String())
		logger().Error(txSpanCtx, "Failed to atomically commit transaction (no effects applied)",
			err,
			ion.String("tx_hash", tx.Hash.Hex()),
			ion.Int("staged_accounts", len(stage.staged())),
			ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
			ion.String("topic", TOPIC),
			ion.String("function", "BlockProcessing.processTransaction"),
		)
		return fmt.Errorf("atomic tx commit failed for %s: %w", tx.Hash.Hex(), err)
	}

	// Clean up the processing marker
	cleanupProcessingMarkers(txSpanCtx, accountsClient, tx.Hash.String())

	duration := time.Since(txStartTime).Seconds()
	txSpan.SetAttributes(attribute.Float64("duration", duration), attribute.String("status", "success"))
	logger().Info(txSpanCtx, "Transaction processed successfully",
		ion.String("tx_hash", tx.Hash.Hex()),
		ion.Float64("duration", duration),
		ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
		ion.String("topic", TOPIC),
		ion.String("function", "BlockProcessing.processTransaction"),
	)

	return nil
}

// addrPtrHex is a nil-safe hex renderer for an optional address (audit B7): a
// contract-deployment tx carries To == nil, and logging tx.To.Hex() directly
// panics the whole block-apply path. Use this for any log/trace of tx.To.
func addrPtrHex(a *common.Address) string {
	if a == nil {
		return "(contract-creation)"
	}
	return a.Hex()
}

// accountExists checks if an account exists in the database. A nil address (a
// contract deployment's absent recipient, audit B7) is reported as "not existing"
// without dereferencing — the caller decides how to handle a missing recipient.
func accountExists(account *common.Address, accountsClient *config.PooledConnection) (bool, error) {
	if account == nil {
		return false, nil
	}
	fmt.Println("Checking if account exists: ", account.Hex()) // Debugging
	_, err := DB_OPs.GetAccount(accountsClient, *account)
	if err != nil {
		if DB_OPs.IsNotFound(err) {
			fmt.Println("Account does not exist: ", account.Hex()) // Debugging
			return false, nil
		}
		fmt.Println("Error checking account existence: ", account.Hex(), "Error: ", err.Error()) // Debugging
		return false, err
	}
	fmt.Println("Account exists: ", account.Hex()) // Debugging
	return true, nil
}

// categorizeDeductionError provides more specific error types for deduction failures
func categorizeDeductionError(err error) error {
	if err == nil {
		return nil
	}

	errStr := err.Error()

	if contains(errStr, "insufficient balance") {
		return fmt.Errorf("insufficient funds: %w", err)
	} else if contains(errStr, "failed to retrieve sender DID") {
		return fmt.Errorf("account not found: %w", err)
	} else if contains(errStr, "invalid balance format") {
		return fmt.Errorf("account data corrupted: %w", err)
	}

	return fmt.Errorf("transaction failed: %w", err)
}

// contains checks if a string contains a substring
func contains(s, substr string) bool {
	return len(s) >= len(substr) && s[:len(substr)] == substr
}

// parseTransaction parses the numeric values in a transaction
func parseTransaction(tx config.Transaction) (*config.ParsedZKTransaction, error) {
	parsed := &config.ParsedZKTransaction{
		Original: &tx,
	}

	// Set the value directly since it's already a *big.Int
	if tx.Value != nil {
		parsed.ValueBig = new(big.Int).Set(tx.Value)
	} else {
		parsed.ValueBig = big.NewInt(0)
	}

	// Determine gas fee based on transaction type.
	// Type 0x0 = Legacy, 0x1 = AccessList, 0x2 = DynamicFee (EIP-1559).
	// The formula lives in config.EffectiveGasPrice — the single source of truth
	// shared with FastsyncV2 delta reconciliation. Do NOT inline fee logic here.
	parsed.EffectiveGasFee = config.EffectiveGasPrice(tx.Type, tx.GasPrice, tx.MaxFee, tx.MaxPriorityFee)

	// Execution-level assertion (defense in depth). The ingress and
	// remote-admission gates (Security.CheckTransactionValues) already reject
	// negative fields, but execution must never apply a negative amount: a
	// negative ValueBig or EffectiveGasFee would invert the balance arithmetic
	// (sender credited, receiver debited). Fail closed here so a tx that reaches
	// execution with a negative field cannot mutate balances.
	if parsed.ValueBig != nil && parsed.ValueBig.Sign() < 0 {
		return nil, fmt.Errorf("negative transaction value in execution: %s", parsed.ValueBig.String())
	}
	if parsed.EffectiveGasFee != nil && parsed.EffectiveGasFee.Sign() < 0 {
		return nil, fmt.Errorf("negative effective gas fee in execution: %s", parsed.EffectiveGasFee.String())
	}

	return parsed, nil
}

// deductFromSender validates and STAGES the sender-side deduction (no DB
// write here — the mutation commits atomically with the rest of the tx via
// ApplyTxAtomic in processTransaction).
func deductFromSender(span_ctx context.Context, tx *config.Transaction, amount string, stage *txStage, blockTimestamp int64) error {
	fromDID := *tx.From
	// Read-through the stage: sees earlier mutations of this same tx.
	didDoc, err := stage.get(fromDID)
	if err != nil {
		return fmt.Errorf("failed to retrieve sender DID %s: %w", fromDID, err)
	}

	// Parse current balance
	currentBalance, ok := new(big.Int).SetString(didDoc.Balance, 10)
	if !ok {
		return fmt.Errorf("invalid balance format for DID %s: %s", fromDID, didDoc.Balance)
	}

	// Foolproof execution-time nonce check (prevents same-block replay).
	// Returns ErrStaleNonce so the caller must fail the whole block (determinism; see the DETERMINISM comment above) rather than rolling
	// back the entire block — the tx was valid at security-check time but the
	// account nonce advanced before ProcessBlockLocally ran.
	if tx.Nonce < didDoc.TxNonce {
		return fmt.Errorf("%w: submitted nonce %d is lower than account's current DB nonce %d", ErrStaleNonce, tx.Nonce, didDoc.TxNonce)
	}

	// Parse amount to deduct
	deductAmount, ok := new(big.Int).SetString(amount, 10)
	if !ok {
		return fmt.Errorf("invalid deduction amount: %s", amount)
	}
	// A negative deduction would ADD to the sender (balance - (-x)). Reject.
	if deductAmount.Sign() < 0 {
		return fmt.Errorf("negative deduction amount for DID %s: %s", fromDID, amount)
	}

	// Check if sufficient balance
	if currentBalance.Cmp(deductAmount) < 0 {
		return fmt.Errorf("insufficient balance for DID %s: has %s, needs %s",
			fromDID, currentBalance.String(), deductAmount.String())
	}

	// Calculate new balance
	newBalance := new(big.Int).Sub(currentBalance, deductAmount)

	// Update balance, TxNonce, and TxCountSent sequentially using the fetched doc
	didDoc.Balance = newBalance.String()
	didDoc.TxNonce = tx.Nonce + 1
	didDoc.TxCountSent = didDoc.TxCountSent + 1
	// LWW timestamp in NANOSECONDS at the source: blockTimestamp is Unix
	// seconds — storing it raw made every nano-stamped sync write beat later
	// live writes by 9 orders of magnitude. Block-timestamp-derived
	// (not wall-clock) so all nodes stamp identical values for the same block.
	// normalizeUpdatedAtNanos remains the compare-time safety net for legacy rows.
	didDoc.UpdatedAt = blockTimestamp * int64(time.Second)

	// Stage only — committed atomically with the tx marker in ApplyTxAtomic.
	stage.put(didDoc)

	logger().Debug(span_ctx, "Deducted amount from sender and updated state",
		ion.String("account", fromDID.String()),
		ion.String("amount", amount),
		ion.String("old_balance", currentBalance.String()),
		ion.String("new_balance", newBalance.String()),
		ion.Uint64("new_nonce", tx.Nonce+1),
		ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
		ion.String("topic", TOPIC),
		ion.String("function", "BlockProcessing.deductFromSender"),
	)

	return nil
}

// addToRecipient validates and STAGES a credit (no DB write here — commits
// atomically with the rest of the tx via ApplyTxAtomic in processTransaction).
// blockTimestamp is used as updatedAt to keep account state deterministic across nodes.
func addToRecipient(span_ctx context.Context, ToAddress common.Address, amount string, stage *txStage, blockTimestamp int64) error {
	// Read-through the stage: credits to an account already touched by this tx
	// (self-send, sender==coinbase, ...) accumulate on the staged document.
	didDoc, err := stage.get(ToAddress)
	if err != nil {
		return fmt.Errorf("failed to retrieve recipient DID %s (account must exist before transfer): %w", ToAddress, err)
	}

	// Parse current balance
	currentBalance, ok := new(big.Int).SetString(didDoc.Balance, 10)
	if !ok {
		return fmt.Errorf("invalid balance format for DID %s: %s", ToAddress, didDoc.Balance)
	}

	// Parse amount to add
	addAmount, ok := new(big.Int).SetString(amount, 10)
	if !ok {
		return fmt.Errorf("invalid addition amount: %s", amount)
	}
	// A negative credit would DEBIT the receiver (balance + (-x)). Reject.
	if addAmount.Sign() < 0 {
		return fmt.Errorf("negative credit amount for DID %s: %s", ToAddress, amount)
	}

	// Calculate new balance
	newBalance := new(big.Int).Add(currentBalance, addAmount)

	// Update the balance and timestamp sequentially using the fetched doc
	didDoc.Balance = newBalance.String()
	// LWW timestamp in NANOSECONDS at the source: blockTimestamp is Unix
	// seconds — storing it raw made every nano-stamped sync write beat later
	// live writes by 9 orders of magnitude. Block-timestamp-derived
	// (not wall-clock) so all nodes stamp identical values for the same block.
	// normalizeUpdatedAtNanos remains the compare-time safety net for legacy rows.
	didDoc.UpdatedAt = blockTimestamp * int64(time.Second)

	// Stage only — committed atomically with the tx marker in ApplyTxAtomic.
	stage.put(didDoc)

	logger().Debug(span_ctx, "Added amount to recipient",
		ion.String("account", ToAddress.String()),
		ion.String("amount", amount),
		ion.String("old_balance", currentBalance.String()),
		ion.String("new_balance", newBalance.String()),
		ion.String("created_at", time.Now().UTC().Format(time.RFC3339)),
		ion.String("topic", TOPIC),
		ion.String("function", "BlockProcessing.addToRecipient"),
	)

	return nil
}
