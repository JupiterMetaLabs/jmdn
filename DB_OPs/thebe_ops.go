package DB_OPs

// thebe_ops.go — consolidated live DB operations.
// Replaces immuclient.go and account_immuclient.go.
// Only functions that are actively used or required by external callers are kept here.
// ImmuDB is fully removed; all operations route through ThebeDB (store.ThebeHandle).

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"gossipnode/DB_OPs/store"
	"gossipnode/DB_OPs/thebegateway"
	"gossipnode/config"

	"github.com/ethereum/go-ethereum/common"
)

// lastBlockStoredUnixNano records when the most recent block was durably stored
// (StoreZKBlock success). The sync monitor reads it as a propagation guard so a
// periodic sync-report does not race an in-flight block write. Thebe-native
// replacement for the old FastsyncV2 sync-struct timestamp.
var lastBlockStoredUnixNano atomic.Int64

// LastBlockStoredAt returns the wall-clock time of the most recent successful
// StoreZKBlock, or the zero time if no block has been stored this process.
func LastBlockStoredAt() time.Time {
	ns := lastBlockStoredUnixNano.Load()
	if ns == 0 {
		return time.Time{}
	}
	return time.Unix(0, ns)
}

// ========================================
// BLOCK-LEVEL OPERATIONS (from immuclient.go)
// ========================================

// Create stores a value with the given key using the connection pool.
// tx:<hash> → blockNumber entries are handled by SQL transactions table.
// All other ImmuDB-specific KV entries are no-ops after ThebeDB migration.
func Create(PooledConnection *config.PooledConnection, key string, value interface{}) error {
	return nil
}

// Read retrieves a value by key — routes sentinel keys through ThebeDB SQL.
func Read(PooledConnection *config.PooledConnection, key string) ([]byte, error) {
	// "latest_block" and "header_latest_block" are derived from SQL MAX(block_number)
	if key == "latest_block" || key == "header_latest_block" {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		h, err := getHandle(nil)
		if err != nil {
			return nil, fmt.Errorf("Read(%q): %w", key, err)
		}
		num, err := h.GetLatestBlockNumber(ctx)
		if err != nil {
			return nil, fmt.Errorf("Read(%q): %w", key, err)
		}
		return json.Marshal(num)
	}
	return nil, fmt.Errorf("Read: key %q not available (ImmuDB removed)", key)
}

// isNotFoundError checks if error is a "not found" error.
func isNotFoundError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "key not found") ||
		strings.Contains(msg, "tbtree: key not found") ||
		// SQL-backed reads (accounts, blocks) surface a missing row this way —
		// it is a genuine "not found", not a transient error.
		strings.Contains(msg, "no rows in result set")
}

// IsNotFound reports whether err is any not-found shape — KV ("key not found",
// "tbtree: key not found") or SQL ("no rows in result set"). Exported canonical
// matcher for callers in other packages (apply path, account manager) that must
// treat a brand-new account — a contract address or a first-time receiver read
// from the SQL-backed store — as missing, not as a transient failure.
func IsNotFound(err error) bool { return isNotFoundError(err) }

// GetDatabaseState returns the current state of the database.
// ImmuDB removed — returns a zeroed DatabaseState.
func GetDatabaseState(_ *config.PooledConnection) (*DatabaseState, error) {
	return &DatabaseState{}, nil
}

// StoreZKBlock stores a complete ZK block in the main database (ThebeDB).
func StoreZKBlock(mainDBClient *config.PooledConnection, block *config.ZKBlock) error {
	if block == nil {
		return fmt.Errorf("StoreZKBlock: block is nil")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	h, err := getHandle(nil)
	if err != nil {
		return fmt.Errorf("StoreZKBlock: %w", err)
	}
	// Single, unconditional projection chain: block → snapshot → [zkproof] →
	// transactions (backend.StoreZKBlock). D-64: the snapshot is the FK parent of
	// transactions and MUST be written for every block, proof or not; the old
	// split here (StoreBlock, then StoreZKBlock ONLY when a proof was present, then
	// a separate per-tx loop) meant a proofless block — every catch-up block —
	// wrote a `blocks` row but no `snapshots` row, so each transaction insert
	// violated fk_txn_snapshot and the tx/snapshot projection was silently lost to
	// the outbox. Routing through the one chain also removes the previous
	// double-write of the block and every transaction on the proof path.
	//
	// All gateway writers are idempotent upserts, so a second pass over a
	// partially-projected block (blocks row present, snapshot missing) COMPLETES
	// the projection instead of failing on the FK (deliverable E).
	if err := h.StoreZKBlock(ctx, block); err != nil {
		return fmt.Errorf("StoreZKBlock: %w", err)
	}

	// D-66: tx_count_sent and tx_nonce are consensus-fingerprint fields
	// (state_fingerprint AccountLeaf) and are maintained AUTHORITATIVELY by the
	// apply path (account_recon: TxCountSent++, TxNonce=nonce+1; persisted via
	// apply_account; monotonic-guarded by merge_account). The previous
	// RefreshAccountTxStats call here RE-DERIVED both from the `transactions`
	// projection (reader.go sqlRefreshAccountTxStats), which (a) is a rebuildable
	// view that must never define a fingerprint field, and (b) went one low the
	// moment a tx row was missing (the D-64 loss), flipping the sender's leaf and
	// causing STATE DIVERGENCE on the next block. The tx_nonce recompute
	// (MAX(nonce)+1 over present rows) can likewise disagree with the applied
	// nonce under accepted future-nonce gaps (Security.go:620). Removed — the
	// apply path is the single source of truth for both.
	lastBlockStoredUnixNano.Store(time.Now().UnixNano())
	return nil
}

// StoreL1CommitRange records that L1 transaction l1TxHash (mined in Ethereum
// block l1BlockNumber) committed L2 blocks [fromBlock..toBlock].
// Append-only — blocks rows are immutable, so L1 finality lives in its own table.
func StoreL1CommitRange(l1TxHash string, l1BlockNumber, fromBlock, toBlock uint64) error {
	if l1TxHash == "" || toBlock < fromBlock {
		return fmt.Errorf("StoreL1CommitRange: invalid args (hash=%q, range=[%d..%d])", l1TxHash, fromBlock, toBlock)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	h, err := getHandle(nil)
	if err != nil {
		return fmt.Errorf("StoreL1CommitRange: %w", err)
	}
	nums := make([]uint64, 0, toBlock-fromBlock+1)
	for b := fromBlock; b <= toBlock; b++ {
		nums = append(nums, b)
	}
	return h.StoreL1Finality(ctx, &thebegateway.L1FinalityRecord{
		Confirmation:  l1TxHash,
		L1BlockNumber: l1BlockNumber,
		BlockNumbers:  nums,
	})
}

// GetL1CommitForBlock returns the L1 tx hash and L1 block number for an L2
// block, or ("", 0, nil) when the block is not yet committed to L1.
func GetL1CommitForBlock(blockNumber uint64) (string, uint64, error) {
	return GetL1CommitForBlockContext(context.Background(), blockNumber)
}

// GetL1CommitForBlockContext is GetL1CommitForBlock bounded by ctx as well as
// its own 10 s read timeout: one l1_finality read, nothing else. The
// latest-L1-commit scan (Service.LatestL1CommitBlock) uses it to test each
// block, so a cancelled or expired request stops the scan.
func GetL1CommitForBlockContext(ctx context.Context, blockNumber uint64) (string, uint64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	h, err := getHandle(nil)
	if err != nil {
		return "", 0, fmt.Errorf("GetL1CommitForBlock: %w", err)
	}
	rec, err := h.GetL1FinalityForBlock(ctx, blockNumber)
	if err != nil {
		if strings.Contains(err.Error(), "no rows") {
			return "", 0, nil
		}
		return "", 0, err
	}
	if rec == nil {
		return "", 0, nil
	}
	return rec.Confirmation, rec.L1BlockNumber, nil
}

// GetZKBlockByNumber retrieves a ZK block by its number from ThebeDB,
// including ZK proof and transaction data.
func GetZKBlockByNumber(mainDBClient *config.PooledConnection, blockNumber uint64) (*config.ZKBlock, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// Honor the connection: a task connection (TaskConn(TaskSync) from the
	// FastSync/ThebeSync serving paths) routes this read to that task's pool;
	// nil keeps the process-wide handle, unchanged.
	h, err := getHandle(mainDBClient)
	if err != nil {
		return nil, fmt.Errorf("GetZKBlockByNumber: %w", err)
	}
	rec, err := h.GetBlock(ctx, blockNumber)
	if err != nil {
		return nil, fmt.Errorf("GetZKBlockByNumber(%d): %w", blockNumber, err)
	}
	blk, convErr := blockRecordToZKBlock(rec)
	if convErr != nil {
		return nil, fmt.Errorf("GetZKBlockByNumber(%d): convert: %w", blockNumber, convErr)
	}
	if err := hydrateBlockProof(ctx, h, blk, blockNumber, "GetZKBlockByNumber"); err != nil {
		return nil, err
	}
	hydrateBlockTransactions(ctx, h, blk, blockNumber)
	hydrateBlockL1Finality(ctx, h, blk, blockNumber)
	return blk, nil
}

// GetZKBlockHeaderByNumber returns block blockNumber WITHOUT its ZK proof,
// transactions or L1 finality: one `blocks` row read, no proof BYTEA (~2.66 MB on
// testnet), no tx fan-out.
//
// Populated: every field blockRecordToZKBlock fills from the blocks row —
// BlockNumber, BlockHash, PrevHash, Timestamp, TxnsRoot, StateRoot, CoinbaseAddr,
// ZKVMAddr, GasLimit, GasUsed, Status and the ExtraData-backed fields
// (CommitteeCertificate, …). EMPTY: ProofHash, StarkProof, Commitment,
// Transactions, L1TxHash/L1BlockNumber.
//
// Use it for tip/linkage/header reads (vote position, sync-monitor tip state,
// previous-block certificate, EVM block context). Anything that hashes,
// re-serves, re-verifies or fingerprints a block MUST keep GetZKBlockByNumber —
// ProofHash and Transactions are part of what those paths cover.
func GetZKBlockHeaderByNumber(blockNumber uint64) (*config.ZKBlock, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	h, err := getHandle(nil)
	if err != nil {
		return nil, fmt.Errorf("GetZKBlockHeaderByNumber: %w", err)
	}
	return zkBlockHeaderFromHandle(ctx, h, blockNumber, "GetZKBlockHeaderByNumber")
}

// zkBlockHeaderFromHandle reads block blockNumber's blocks row from h and
// converts it. op names the caller in the error.
func zkBlockHeaderFromHandle(ctx context.Context, h store.ThebeHandle, blockNumber uint64, op string) (*config.ZKBlock, error) {
	rec, err := h.GetBlock(ctx, blockNumber)
	if err != nil {
		return nil, fmt.Errorf("%s(%d): %w", op, blockNumber, err)
	}
	blk, convErr := blockRecordToZKBlock(rec)
	if convErr != nil {
		return nil, fmt.Errorf("%s(%d): convert: %w", op, blockNumber, convErr)
	}
	return blk, nil
}

// hydrateBlockProof restores blk's ZK proof fields (ProofHash, StarkProof,
// Commitment) from its zk_proofs row. op names the caller in the error.
//
// D-65: a genuine "no proof row" is fine — proofless blocks are legitimate and,
// with D-64, still project fully. But a REAL read error (connection, decode)
// must NOT be swallowed: silently returning a block with empty
// ProofHash/StarkProof is exactly how a served/reconstructed block lost its
// proof and cascaded proofless blocks across the fleet. Surface it.
func hydrateBlockProof(ctx context.Context, h store.ThebeHandle, blk *config.ZKBlock, blockNumber uint64, op string) error {
	proof, err := h.GetZKProof(ctx, blockNumber)
	if err == nil {
		zkProofRecordToZKBlock(proof, blk)
		return nil
	}
	if !IsNotFound(err) {
		return fmt.Errorf("%s(%d): zk proof read: %w", op, blockNumber, err)
	}
	return nil
}

// hydrateBlockTransactions sets blk.Transactions from the block's transaction
// rows, each stamped with the block time (the tx row has none). A read error
// leaves blk.Transactions unset: the block is returned without transactions
// rather than failing, as the full block reads have always done.
func hydrateBlockTransactions(ctx context.Context, h store.ThebeHandle, blk *config.ZKBlock, blockNumber uint64) {
	txRecs, err := h.GetTransactionsByBlock(ctx, blockNumber)
	if err != nil {
		return
	}
	blk.Transactions = make([]config.Transaction, 0, len(txRecs))
	for _, r := range txRecs {
		if t := txRecordToTransaction(r); t != nil {
			t.Timestamp = uint64(blk.Timestamp)
			blk.Transactions = append(blk.Transactions, *t)
		}
	}
}

// hydrateBlockL1Finality sets blk's L1 commit fields. Best-effort: they are
// absent until commitRollup mines on L1, and a read error leaves them empty.
func hydrateBlockL1Finality(ctx context.Context, h store.ThebeHandle, blk *config.ZKBlock, blockNumber uint64) {
	if l1rec, err := h.GetL1FinalityForBlock(ctx, blockNumber); err == nil && l1rec != nil {
		blk.L1TxHash = l1rec.Confirmation
		blk.L1BlockNumber = l1rec.L1BlockNumber
	}
}

// GetZKBlockByNumberForRPC returns block blockNumber for the RPC block reads
// (eth_getBlockByNumber, the latest-L1-commit lookup, WebSocket newHeads and
// gRPC GetBlockByNumber) WITHOUT its ZK proof.
//
// Those views need the blocks row, the transactions (hashes or full txs, and
// the receipts and logs bloom built from them) and L1 finality. None of them
// carries the proof, and the receipts root no longer depends on it (it is
// Ethereum's receipts trie root, see config/utils.GenerateReceiptRoot), so the
// zk_proofs row (~2.66 MB on testnet, plus the reader-cache entry a miss
// writes) is never read.
//
// Reads, in order: blocks row; transactions; L1 finality. A blocks-row error
// is returned (a missing block stays a not-found error); a transaction or L1
// read error leaves those fields empty, as GetZKBlockByNumber does. Unlike
// GetZKBlockByNumber, a proof read error cannot fail this read, because the
// proof is not read.
//
// ctx bounds the reads (a cancelled or expired request stops them); each call
// is also capped at 5 s, as GetZKBlockByNumber is. A nil ctx means
// context.Background().
//
// ProofHash, StarkProof and Commitment are EMPTY. Anything that hashes,
// re-serves, re-verifies or fingerprints a block MUST use GetZKBlockByNumber.
func GetZKBlockByNumberForRPC(ctx context.Context, blockNumber uint64) (*config.ZKBlock, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	h, err := getHandle(nil)
	if err != nil {
		return nil, fmt.Errorf("GetZKBlockByNumberForRPC: %w", err)
	}
	blk, err := zkBlockHeaderFromHandle(ctx, h, blockNumber, "GetZKBlockByNumberForRPC")
	if err != nil {
		return nil, err
	}
	hydrateBlockTransactions(ctx, h, blk, blockNumber)
	hydrateBlockL1Finality(ctx, h, blk, blockNumber)
	return blk, nil
}

// GetZKBlockByHashForRPC is GetZKBlockByNumberForRPC for eth_getBlockByHash and
// gRPC GetBlockByHash: the blocks row (by hash) and the transactions, never the
// ZK proof.
//
// It keeps GetZKBlockByHash's other semantics: L1 finality is not read
// (eth_getBlockByHash has never carried l1TxHash/l1BlockNumber), a missing
// hash is an error, and a transaction read error leaves the block without
// transactions.
//
// ctx bounds the reads as for GetZKBlockByNumberForRPC (5 s cap per call; nil
// means context.Background()).
//
// ProofHash, StarkProof and Commitment are EMPTY. Anything that hashes,
// re-serves, re-verifies or fingerprints a block MUST use GetZKBlockByHash.
func GetZKBlockByHashForRPC(ctx context.Context, blockHash string) (*config.ZKBlock, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	h, err := getHandle(nil)
	if err != nil {
		return nil, fmt.Errorf("GetZKBlockByHashForRPC: %w", err)
	}
	rec, err := h.GetBlockByHash(ctx, blockHash)
	if err != nil {
		return nil, fmt.Errorf("GetZKBlockByHashForRPC(%s): %w", blockHash, err)
	}
	blk, convErr := blockRecordToZKBlock(rec)
	if convErr != nil {
		return nil, convErr
	}
	hydrateBlockTransactions(ctx, h, blk, rec.BlockNumber)
	return blk, nil
}

// MaxBlockHashRange bounds one GetBlockHashRange call (to-from+1). The RPC
// layer enforces the same limit (jmdt_getBlockHashes).
const MaxBlockHashRange = 64

// BlockHashAt is one block's height and hash.
type BlockHashAt struct {
	Number uint64
	Hash   common.Hash
}

// GetBlockHashRange returns the height and hash of every stored block in
// [from, to], ascending; heights with no block (above the tip, pruned) are
// absent. It reads only block_number and block_hash: one range scan of the
// blocks primary key, no ZK proof, transactions, L1 finality or cache.
//
// Hash is the stored block_hash parsed exactly as blockRecordToZKBlock parses
// it (common.HexToHash), so it equals ZKBlock.BlockHash from
// GetZKBlockByNumber and the "hash" of eth_getBlockByNumber.
//
// A range wider than MaxBlockHashRange, or from > to, is an error. The read
// runs under ctx with the 5 s per-read deadline used by the block reads here.
func GetBlockHashRange(ctx context.Context, mainDBClient *config.PooledConnection, from, to uint64) ([]BlockHashAt, error) {
	if from > to {
		return nil, fmt.Errorf("GetBlockHashRange: from(%d) > to(%d)", from, to)
	}
	if to-from >= MaxBlockHashRange {
		return nil, fmt.Errorf("GetBlockHashRange: range %d..%d exceeds %d heights", from, to, MaxBlockHashRange)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	h, err := getHandle(mainDBClient)
	if err != nil {
		return nil, fmt.Errorf("GetBlockHashRange: %w", err)
	}
	refs, err := h.GetBlockHashRange(ctx, from, to)
	if err != nil {
		return nil, fmt.Errorf("GetBlockHashRange(%d,%d): %w", from, to, err)
	}
	out := make([]BlockHashAt, 0, len(refs))
	for _, r := range refs {
		out = append(out, BlockHashAt{Number: r.BlockNumber, Hash: common.HexToHash(r.BlockHash)})
	}
	return out, nil
}

// ReadZKBlockByNumber retrieves a ZK block by number using ThebeDB.
// Delegates to GetZKBlockByNumber (ThebeDB-backed).
//
// Time: O(1); Space: O(block size)
func ReadZKBlockByNumber(ctx context.Context, mainDBClient *config.PooledConnection, blockNumber uint64) (*config.ZKBlock, error) {
	return GetZKBlockByNumber(mainDBClient, blockNumber)
}

// GetLatestBlockNumber returns the latest block number from ThebeDB.
func GetLatestBlockNumber(ctx context.Context, mainDBClient *config.PooledConnection) (uint64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	h, err := getHandle(mainDBClient) // task routing; nil = process handle
	if err != nil {
		return 0, fmt.Errorf("GetLatestBlockNumber: %w", err)
	}
	return h.GetLatestBlockNumber(ctx)
}

// ========================================
// ACCOUNT TYPES (from account_immuclient.go)
// ========================================

// Account represents an on-chain account stored in ThebeDB.
// This will be stored in the DB.
type Account struct {
	// Legacy DID fields (for backward compatibility)
	DIDAddress string `json:"did,omitempty"`

	// New PublicKey based fields
	Nonce       uint64         `json:"nonce"`   // Unique deterministic ID for Fastsync ART (migrated from old nonce)
	Address     common.Address `json:"address"` // Derived from PublicKey
	Balance     string         `json:"balance,omitempty"`
	TxNonce     uint64         `json:"tx_nonce"`      // Real Ethereum Nonce
	TxCountSent uint64         `json:"tx_count_sent"` // Tracks actual analytical transactions sent

	// Account metadata
	AccountType string `json:"account_type"` // "did" or "publickey"
	CreatedAt   int64  `json:"created_at"`
	UpdatedAt   int64  `json:"updated_at"`

	// Optional metadata
	Metadata map[string]interface{} `json:"metadata,omitempty"`
}

// AccountsSet is a set of accounts keyed by hex address.
type AccountsSet struct {
	Accounts map[string]*Account
}

// NewAccountsSet creates an empty AccountsSet.
func NewAccountsSet() *AccountsSet {
	return &AccountsSet{
		Accounts: make(map[string]*Account),
	}
}

// Add inserts an address into the set (with a nil Account placeholder).
func (s *AccountsSet) Add(address common.Address) {
	s.Accounts[address.Hex()] = nil
}

// ========================================
// ACCOUNT OPERATIONS (from account_immuclient.go)
// ========================================

// CreateAccount creates an Account from DID and Address and stores it via ThebeDB.
func CreateAccount(PooledConnection *config.PooledConnection, DIDAddress string, Address common.Address, metadata map[string]interface{}) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	h, err := getHandle(nil)
	if err != nil {
		return fmt.Errorf("CreateAccount: %w", err)
	}
	now := time.Now().UTC().UnixNano()
	return h.CreateAccount(ctx, &store.Account{
		DIDAddress:  DIDAddress,
		Address:     Address,
		Balance:     "0",
		Nonce:       0,
		AccountType: "publickey",
		Metadata:    metadata,
		CreatedAt:   now,
		UpdatedAt:   now,
	})
}

// storeAccount stores a Key document in the accounts database via ThebeDB.
// A write whose append fails is retried later through the outbox.
func storeAccount(_ *config.PooledConnection, KeyDoc *Account) error {
	return storeAccountCtx(context.Background(), KeyDoc)
}

// storeAccountNow stores a Key document like storeAccount, but a failed
// append is returned and never retried through the outbox: the write lands now
// or not at all. For the block apply path and its rollback, which undo or halt
// on a failed write (thebegateway.WithoutOutbox).
func storeAccountNow(KeyDoc *Account) error {
	return storeAccountCtx(thebegateway.WithoutOutbox(context.Background()), KeyDoc)
}

// RestoreAccount writes a full account document for a rollback: like
// UpdateAccount, but never retried through the outbox (storeAccountNow).
func RestoreAccount(doc *Account) error {
	if doc == nil || doc.Address == (common.Address{}) {
		return fmt.Errorf("RestoreAccount: invalid account")
	}
	return storeAccountNow(doc)
}

func storeAccountCtx(parent context.Context, KeyDoc *Account) error {
	if KeyDoc == nil {
		return fmt.Errorf("key document cannot be nil")
	}
	if KeyDoc.Address == (common.Address{}) {
		return fmt.Errorf("Address cannot be empty")
	}
	ctx, cancel := context.WithTimeout(parent, 7*time.Second)
	defer cancel()
	h, err := getHandle(nil)
	if err != nil {
		return fmt.Errorf("storeAccount: %w", err)
	}
	now := time.Now().UTC().UnixNano()
	return h.CreateAccount(ctx, &store.Account{
		DIDAddress:  KeyDoc.DIDAddress,
		Address:     KeyDoc.Address,
		Balance:     KeyDoc.Balance,
		Nonce:       KeyDoc.Nonce,
		TxNonce:     KeyDoc.TxNonce,
		TxCountSent: KeyDoc.TxCountSent,
		AccountType: KeyDoc.AccountType,
		Metadata:    KeyDoc.Metadata,
		CreatedAt:   KeyDoc.CreatedAt,
		UpdatedAt:   now,
	})
}

// GetAccount retrieves an Account by address from ThebeDB. It is
// GetAccountCtx with no caller context (only the 5 s cap); the connection
// argument is not used.
func GetAccount(PooledConnection *config.PooledConnection, address common.Address) (*Account, error) {
	return GetAccountCtx(context.Background(), address)
}

// GetAccountCtx is GetAccount bounded by the caller's ctx as well as the 5 s
// cap, so a read for a cancelled request (an RPC client that went away) stops
// instead of running on. ctx must not be nil.
func GetAccountCtx(parent context.Context, address common.Address) (*Account, error) {
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	h, hErr := getHandle(nil)
	if hErr != nil {
		return nil, fmt.Errorf("GetAccount: %w", hErr)
	}
	sa, err := h.GetAccount(ctx, address.Hex())
	if err != nil {
		return nil, fmt.Errorf("GetAccount(%s): %w", address.Hex(), err)
	}
	if sa == nil {
		return nil, fmt.Errorf("key not found")
	}
	return &Account{
		DIDAddress:  sa.DIDAddress,
		Address:     sa.Address,
		Balance:     sa.Balance,
		Nonce:       sa.Nonce,
		TxNonce:     sa.TxNonce,
		TxCountSent: sa.TxCountSent,
		AccountType: sa.AccountType,
		CreatedAt:   sa.CreatedAt,
		UpdatedAt:   sa.UpdatedAt,
		Metadata:    sa.Metadata,
	}, nil
}

// GetTransactionsByAccount retrieves all transactions associated with a given account address via ThebeDB.
func GetTransactionsByAccount(PooledConnection *config.PooledConnection, accountAddr *common.Address) ([]*config.Transaction, error) {
	if accountAddr == nil {
		return nil, fmt.Errorf("GetTransactionsByAccount: nil address")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	h, err := getHandle(nil)
	if err != nil {
		return nil, fmt.Errorf("GetTransactionsByAccount: %w", err)
	}
	recs, err := h.GetTransactionsByAddress(ctx, accountAddr.Hex(), 500)
	if err != nil {
		return nil, fmt.Errorf("GetTransactionsByAccount(%s): %w", accountAddr.Hex(), err)
	}
	txs := make([]*config.Transaction, 0, len(recs))
	for _, r := range recs {
		txs = append(txs, txRecordToConfig(r))
	}
	stampTxTimestamps(ctx, h, recs, txs)
	return txs, nil
}

// DBTx pairs a config.Transaction with its DB placement metadata.
// Used by Nodeinfo adapters to build types.DBTransaction with a real
// BlockNumber — reconciliation resolves coinbase/ZKVM per-tx via BlockNumber.
type DBTx struct {
	Tx          *config.Transaction
	BlockNumber uint64
	TxIndex     uint16
	GasFeeWei   string // recorded fee from the gas_fee_wei column ("" for legacy rows)
}

// GetDBTransactionsByAccount retrieves all transactions for an account with
// block placement metadata preserved.
func GetDBTransactionsByAccount(accountAddr *common.Address) ([]DBTx, error) {
	if accountAddr == nil {
		return nil, fmt.Errorf("GetDBTransactionsByAccount: nil address")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	h, err := getHandle(nil)
	if err != nil {
		return nil, fmt.Errorf("GetDBTransactionsByAccount: %w", err)
	}
	recs, err := h.GetTransactionsByAddress(ctx, accountAddr.Hex(), 0x7fffffff)
	if err != nil {
		return nil, fmt.Errorf("GetDBTransactionsByAccount(%s): %w", accountAddr.Hex(), err)
	}
	out := make([]DBTx, 0, len(recs))
	for _, r := range recs {
		out = append(out, DBTx{Tx: txRecordToConfig(r), BlockNumber: r.BlockNumber, TxIndex: uint16(r.TxIndex), GasFeeWei: r.GasFeeWei})
	}
	return out, nil
}

// GetDBTransactionsByAccountInRange retrieves transactions for an account within
// [fromBlock, toBlock] inclusive, with block placement metadata preserved.
// Hot path for CatchUp ReconcileWithDeltas.
func GetDBTransactionsByAccountInRange(accountAddr *common.Address, fromBlock, toBlock uint64) ([]DBTx, error) {
	if accountAddr == nil {
		return nil, fmt.Errorf("GetDBTransactionsByAccountInRange: nil address")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	h, err := getHandle(nil)
	if err != nil {
		return nil, fmt.Errorf("GetDBTransactionsByAccountInRange: %w", err)
	}
	recs, err := h.GetTransactionsByAddressInRange(ctx, accountAddr.Hex(), fromBlock, toBlock)
	if err != nil {
		return nil, fmt.Errorf("GetDBTransactionsByAccountInRange(%s): %w", accountAddr.Hex(), err)
	}
	out := make([]DBTx, 0, len(recs))
	for _, r := range recs {
		out = append(out, DBTx{Tx: txRecordToConfig(r), BlockNumber: r.BlockNumber, TxIndex: uint16(r.TxIndex), GasFeeWei: r.GasFeeWei})
	}
	return out, nil
}

// ========================================
// ART NONCE (from account_immuclient.go)
// ========================================

// ========================================
// CONVERSION HELPERS (from account_immuclient.go)
// ========================================

// stampTxTimestamps fills Transaction.Timestamp (epoch seconds) from the
// containing block's timestamp — one header read per distinct block, so a
// 500-tx account page over a few blocks costs a few reads, not 500. On any
// read error the placeholder (block number, see txRecordToConfig) is kept, so
// the explorer's 1/1/1970 symptom can only improve, never regress. recs and
// txs are parallel slices.
func stampTxTimestamps(ctx context.Context, h store.ThebeHandle, recs []*thebegateway.TransactionRecord, txs []*config.Transaction) {
	if h == nil {
		return
	}
	seen := map[uint64]uint64{}
	for i, r := range recs {
		if r == nil || i >= len(txs) || txs[i] == nil {
			continue
		}
		ts, ok := seen[r.BlockNumber]
		if !ok {
			if blk, err := h.GetBlock(ctx, r.BlockNumber); err == nil && blk != nil && !blk.Timestamp.IsZero() {
				ts = uint64(blk.Timestamp.Unix())
			}
			seen[r.BlockNumber] = ts
		}
		if ts != 0 {
			txs[i].Timestamp = ts
		}
	}
}

// txRecordToConfig converts a thebegateway.TransactionRecord to *config.Transaction.
func txRecordToConfig(r *thebegateway.TransactionRecord) *config.Transaction {
	tx := &config.Transaction{}
	tx.Hash = common.HexToHash(r.TxHash)
	if r.FromAddr != "" {
		addr := common.HexToAddress(r.FromAddr)
		tx.From = &addr
	}
	if r.ToAddr != nil && *r.ToAddr != "" {
		addr := common.HexToAddress(*r.ToAddr)
		tx.To = &addr
	}
	tx.Nonce, _ = strconv.ParseUint(r.Nonce, 10, 64)
	tx.GasLimit, _ = strconv.ParseUint(r.GasLimit, 10, 64)
	if r.ValueWei != "" {
		v := new(big.Int)
		v.SetString(r.ValueWei, 10)
		tx.Value = v
	}
	if r.GasPriceWei != "" {
		gp := new(big.Int)
		gp.SetString(r.GasPriceWei, 10)
		tx.GasPrice = gp
	}
	if r.MaxFeeWei != "" {
		if n, ok := new(big.Int).SetString(strings.TrimSpace(r.MaxFeeWei), 10); ok {
			tx.MaxFee = n
		}
	}
	if r.MaxPriorityFeeWei != "" {
		if n, ok := new(big.Int).SetString(strings.TrimSpace(r.MaxPriorityFeeWei), 10); ok {
			tx.MaxPriorityFee = n
		}
	}
	tx.Type = uint8(r.Type)
	tx.Data = r.Data
	// TransactionRecord carries no time of its own. Leave the containing block
	// NUMBER here as a placeholder (explorers detect values < 1e9 as "not a
	// time"); read paths that return txs to clients call stampTxTimestamps to
	// replace it with the block's epoch-seconds timestamp.
	tx.Timestamp = r.BlockNumber

	// Signature: SigR/SigS are stored as base-16 (no 0x) via big.Int.Text(16) in
	// toTransactionRecord, and CHAR(66) pads with trailing spaces — so trim space
	// and any 0x prefix before parsing base 16. Without this, R/S/V come back nil
	// and eth_getTransactionByHash marshals r=s=v=0 even though the row is signed
	// (breaks wallets/explorers that re-verify the signature, e.g. MetaMask never
	// leaving "pending"). SigV=0 is a valid type-2 y-parity, so set V unconditionally.
	parseSig := func(s string) *big.Int {
		s = strings.TrimSpace(s)
		s = strings.TrimPrefix(s, "0x")
		s = strings.TrimPrefix(s, "0X")
		if s == "" {
			return nil
		}
		n, ok := new(big.Int).SetString(s, 16)
		if !ok {
			return nil
		}
		return n
	}
	tx.V = new(big.Int).SetUint64(r.SigV)
	if n := parseSig(r.SigR); n != nil {
		tx.R = n
	}
	if n := parseSig(r.SigS); n != nil {
		tx.S = n
	}
	return tx
}
