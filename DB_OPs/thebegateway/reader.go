// MODULE: DB_OPs/thebegateway/reader.go
// PURPOSE: Concrete ThebeReader — read-through cache over PostgreSQL projection.
//          Cache hit → return. Miss → SQL query → cache SET with TTL → return.
//          Phase 7: contract code/nonce/storage/meta read directly from BadgerDB KV via ThebeKVStore.
//          Contract receipts use the standard SQL read-through cache pattern.
//
// CORE DATA STRUCTURES:
//   - thebeReader: holds sqlQuerier (interface) + ThebeKVStore (interface) + cache.Cache (interface, may be nil).
//     Stateless per-call. Safe for concurrent use.
//   - sqlQuerier: local interface over *sql.DB — accepts QueryRowContext + QueryContext.
//     Allows test injection of mock DB without real PostgreSQL.
//
// TO MODIFY BEHAVIOR:
//   - Change SQL for a method: edit the corresponding sqlGet* constant
//   - Add new read method: add to ThebeReader interface + implement read() pattern here
//   - Swap cache backend: inject different cache.Cache — reader unchanged
//
// DO NOT:
//   - Import gossipnode/DB_OPs (cycle risk)
//   - Use fmt.Sprintf for SQL queries (parameterized only)
//   - Ignore rows.Err() after scan loops
//
// EXTENSION POINT: new entity read → new sqlGet* constant + method following read() pattern
//
// CHANGE SCENARIOS:
//   Phase 7 contract reads: DONE — GetContractCode/Nonce/Storage/Meta use KV; GetContractReceipt uses SQL
//   Disable cache: inject nil cache.Cache — reader falls through to SQL always

package thebegateway

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/JupiterMetaLabs/ThebeDB/pkg/cache"
	"github.com/JupiterMetaLabs/ThebeDB/pkg/kv"
	"github.com/lib/pq"
)

// sqlQuerier is the minimal *sql.DB surface used by thebeReader.
// *sql.DB satisfies this interface.
type sqlQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// scanner abstracts *sql.Row and *sql.Rows so scan helpers work for both single and multi-row queries.
type scanner interface {
	Scan(dest ...any) error
}

type thebeReader struct {
	db    sqlQuerier
	kv    ThebeKVStore
	cache cache.Cache // nil = cache disabled
}

// NewThebeReader constructs a ThebeReader.
// db: *sql.DB pointing at the PostgreSQL projection database
// kv: ThebeKVStore for direct contract KV reads; may be nil (contract KV reads will error)
// c: cache.Cache implementation; nil disables caching (all reads hit SQL directly)
func NewThebeReader(db *sql.DB, kv ThebeKVStore, c cache.Cache) ThebeReader {
	return &thebeReader{db: db, kv: kv, cache: c}
}

// Compile-time interface check.
var _ ThebeReader = (*thebeReader)(nil)

// MaxTxRefPageSize bounds one page of transaction references.
//
// limit originates in an HTTP query parameter and travels here through the
// TxStore interface. Both HTTP callers already clamp it to 100, but a bound
// that every caller has to remember is not a bound: a new caller that forgot
// would hand an unbounded LIMIT to Postgres and size a slice from it, which is
// an out-of-memory denial of service (CWE-770). CodeQL cannot follow those
// clamps across the interface and reports it as
// go/uncontrolled-allocation-size on the make() in
// GetTransactionRefsByAddress.
//
// Defined in this package rather than in DB_OPs because reader.go must not
// import DB_OPs (cycle risk — see the header). DB_OPs.TransactionRefsByAddress
// clamps to this same constant, so the bound holds whether a caller arrives
// through that helper or straight through the interface.
const MaxTxRefPageSize = 100

// Package-level SQL constants — never fmt.Sprintf for SQL.
const (
	sqlGetLatestBlock = `
        SELECT block_number, block_hash, parent_hash, timestamp, txs_root, state_root,
               logs_bloom, coinbase_addr, zkvm_addr, gas_limit, gas_used, status, extra_data
        FROM blocks
        ORDER BY block_number DESC
        LIMIT 1`

	sqlGetBlock = `
        SELECT block_number, block_hash, parent_hash, timestamp, txs_root, state_root,
               logs_bloom, coinbase_addr, zkvm_addr, gas_limit, gas_used, status, extra_data
        FROM blocks WHERE block_number = $1`

	sqlGetAccount = `
        SELECT address, did_address, balance_wei, nonce, tx_nonce, tx_count_sent, account_type, metadata,
               created_at, updated_at
        FROM accounts WHERE LOWER(address) = LOWER($1)`

	sqlGetTransaction = `
        SELECT tx_hash, block_number, tx_index, from_addr, to_addr, value_wei, nonce,
               type, gas_limit, gas_price_wei, max_fee_wei, max_priority_fee_wei,
               gas_fee_wei, data, access_list, sig_v, sig_r, sig_s, chain_id
        FROM transactions WHERE tx_hash = $1`

	sqlGetLatestTxsByAddr = `
        SELECT tx_hash, block_number, tx_index, from_addr, to_addr, value_wei, nonce,
               type, gas_limit, gas_price_wei, max_fee_wei, max_priority_fee_wei,
               gas_fee_wei, data, access_list, sig_v, sig_r, sig_s, chain_id
        FROM transactions
        WHERE from_addr = $1 OR to_addr = $1
        ORDER BY block_number DESC, tx_index DESC
        LIMIT $2`

	sqlGetTxsByAddrInRange = `
        SELECT tx_hash, block_number, tx_index, from_addr, to_addr, value_wei, nonce,
               type, gas_limit, gas_price_wei, max_fee_wei, max_priority_fee_wei,
               gas_fee_wei, data, access_list, sig_v, sig_r, sig_s, chain_id
        FROM transactions
        WHERE (from_addr = $1 OR to_addr = $1)
          AND block_number >= $2 AND block_number <= $3
        ORDER BY block_number ASC, tx_index ASC`

	// sqlGetSentTxNonceHighWater: over the sender's outgoing txs at or below a
	// height, the newest block and the HIGHEST nonce. Highest, not the newest
	// row's: the chain has committed a sender's lower (even repeated) nonces
	// after higher ones (mainnet blocks 2195-2202), and the applied TxNonce is
	// monotonic (merge_account), so it tracks max(nonce)+1. Index-only scan
	// on idx_txn_from_block_nonce. nonce is NUMERIC(78,0): read as text and
	// parsed, so a value above BIGINT cannot fail a cast. No rows → NULLs.
	sqlGetSentTxNonceHighWater = `
        SELECT max(block_number), max(nonce)::text
        FROM transactions
        WHERE from_addr = $1 AND block_number <= $2`

	sqlGetBlocksByRewardAddr = `
        SELECT block_number, block_hash, parent_hash, timestamp, txs_root, state_root,
               logs_bloom, coinbase_addr, zkvm_addr, gas_limit, gas_used, status, extra_data
        FROM blocks
        WHERE (LOWER(coinbase_addr) = LOWER($1) OR LOWER(zkvm_addr) = LOWER($1))
          AND block_number >= $2 AND block_number <= $3
        ORDER BY block_number ASC`

	// sqlGetBlocksByFeeRecipient finds blocks whose persisted buddy fee-split
	// (extra_data.fee_recipients, a JSON string of [{addr,weight}...]) credits the
	// given address. $1 is the 40-hex address body (no 0x, lowercased) matched
	// case-insensitively, since common.Address serializes checksummed. This is an
	// UNINDEXED substring scan — fine for operator reporting; for hot paths add a
	// GIN index over a nested-jsonb form of fee_recipients.
	sqlGetBlocksByFeeRecipient = `
        SELECT block_number, block_hash, parent_hash, timestamp, txs_root, state_root,
               logs_bloom, coinbase_addr, zkvm_addr, gas_limit, gas_used, status, extra_data
        FROM blocks
        WHERE extra_data->>'fee_recipients' ILIKE '%' || $1 || '%'
          AND block_number >= $2 AND block_number <= $3
        ORDER BY block_number ASC`

	sqlGetZKProof = `
        SELECT block_number, proof_hash, stark_proof, commitment
        FROM zk_proofs WHERE block_number = $1`

	sqlGetL1FinalityForBlock = `
        SELECT confirmation, l1_block_number, block_numbers
        FROM l1_finality
        WHERE block_numbers @> ARRAY[$1]::bigint[]
        ORDER BY created_at DESC
        LIMIT 1`

	sqlGetSnapshot = `
        SELECT block_number, block_hash, created_at
        FROM snapshots WHERE block_number = $1`

	// Phase 2.0 — bulk and alternate-key reads
	sqlGetBlockByHash = `
        SELECT block_number, block_hash, parent_hash, timestamp, txs_root, state_root,
               logs_bloom, coinbase_addr, zkvm_addr, gas_limit, gas_used, status, extra_data
        FROM blocks WHERE block_hash = $1
        ORDER BY block_number LIMIT 1`

	sqlBulkGetBlocks = `
        SELECT block_number, block_hash, parent_hash, timestamp, txs_root, state_root,
               logs_bloom, coinbase_addr, zkvm_addr, gas_limit, gas_used, status, extra_data
        FROM blocks WHERE block_number >= $1 AND block_number <= $2
        ORDER BY block_number ASC`

	sqlGetBlockHashes = `
        SELECT block_number, block_hash FROM blocks WHERE block_number = ANY($1)`

	// sqlGetBlockHashRange: one range scan of blocks_pkey, two columns. No
	// extra_data (JSONB, may be TOASTed), no proof, no transactions.
	sqlGetBlockHashRange = `
        SELECT block_number, block_hash FROM blocks
        WHERE block_number BETWEEN $1 AND $2
        ORDER BY block_number`

	sqlGetAccountByDID = `
        SELECT address, did_address, balance_wei, nonce, tx_nonce, tx_count_sent, account_type, metadata,
               created_at, updated_at
        FROM accounts WHERE LOWER(did_address) = LOWER($1)
           OR LOWER(address) = LOWER($1)
        LIMIT 1`

	sqlBulkGetAccounts = `
        SELECT address, did_address, balance_wei, nonce, tx_nonce, tx_count_sent, account_type, metadata,
               created_at, updated_at
        FROM accounts WHERE address = ANY($1)`

	sqlListAccounts = `
        SELECT address, did_address, balance_wei, nonce, tx_nonce, tx_count_sent, account_type, metadata,
               created_at, updated_at
        FROM accounts ORDER BY created_at ASC`

	// ORDER BY LOWER(address): node-INDEPENDENT (address is the unique PK, and
	// lowercasing matches consensushash.normAddr). This is the P2.5 fingerprint's
	// source order — ComputeAccountStateFingerprintV1 streams these pages straight
	// into StateFingerprinterV1.FoldAccount, which REQUIRES ascending normalized-
	// address order. The old ORDER BY created_at (per-node wall clock) made the
	// streamed digest both non-canonical and divergent for any node with a
	// different insertion history (late join, fast-sync, snapshot restore).
	sqlListAccountsPaginated = `
        SELECT address, did_address, balance_wei, nonce, tx_nonce, tx_count_sent, account_type, metadata,
               created_at, updated_at
        FROM accounts ORDER BY LOWER(address) ASC
        LIMIT $1 OFFSET $2`

	// Keyset page over the SAME canonical order as sqlListAccountsPaginated
	// (ascending LOWER(address)). Served by idx_accounts_address_lower_leaf: each page
	// is an index range scan of `limit` rows instead of sorting the whole table
	// and skipping OFFSET rows (which made a full listing O(N^2) and ran on every
	// block via the state fingerprint and on every FastSync account page).
	//
	// The cursor compares on LOWER(address) only, so it is independent of the
	// case the caller formats the cursor in, and strictly advances — a listing
	// can never revisit a row (no infinite loop). Addresses are written in one
	// form (backend.toAccountRecord: common.Address.Hex()), so two rows differing
	// only by case do not occur; if one ever did, keyset would return the first
	// and skip the variant rather than loop.
	sqlListAccountsAfter = `
        SELECT address, did_address, balance_wei, nonce, tx_nonce, tx_count_sent, account_type, metadata,
               created_at, updated_at
        FROM accounts
        WHERE LOWER(address) > LOWER($1)
        ORDER BY LOWER(address) ASC, address ASC
        LIMIT $2`

	// sqlListAccountsAfter restricted to the state-fingerprint leaf columns:
	// identical WHERE, ORDER BY and LIMIT, so it returns the same rows in the
	// same order page for page. Every column it reads is in
	// idx_accounts_address_lower_leaf, so on all-visible pages it is an
	// index-only scan (no heap fetch per account).
	sqlListAccountLeavesAfter = `
        SELECT address, balance_wei, tx_nonce, tx_count_sent
        FROM accounts
        WHERE LOWER(address) > LOWER($1)
        ORDER BY LOWER(address) ASC, address ASC
        LIMIT $2`

	sqlCountAccounts = `SELECT COUNT(*) FROM accounts`

	sqlGetAccountsByNonces = `
        SELECT address, did_address, balance_wei, nonce, tx_nonce, tx_count_sent, account_type, metadata,
               created_at, updated_at
        FROM accounts WHERE nonce = ANY($1)`

	sqlGetTxsByBlock = `
        SELECT tx_hash, block_number, tx_index, from_addr, to_addr, value_wei, nonce,
               type, gas_limit, gas_price_wei, max_fee_wei, max_priority_fee_wei,
               gas_fee_wei, data, access_list, sig_v, sig_r, sig_s, chain_id
        FROM transactions WHERE block_number = $1
        ORDER BY tx_index ASC`

	sqlGetTxsPaginated = `
        SELECT tx_hash, block_number, tx_index, from_addr, to_addr, value_wei, nonce,
               type, gas_limit, gas_price_wei, max_fee_wei, max_priority_fee_wei,
               gas_fee_wei, data, access_list, sig_v, sig_r, sig_s, chain_id
        FROM transactions
        ORDER BY block_number DESC, tx_index DESC
        LIMIT $1 OFFSET $2`

	sqlCountTransactions = `SELECT COUNT(*) FROM transactions`

	// Address-paginated listing (explorer / eth_getTransactionsByAddress).
	// Addresses are stored checksummed (common.Address.Hex()); callers pass the
	// same form so idx_txn_from_addr / idx_txn_to_addr are used directly.
	sqlCountTxsByAddr = `SELECT COUNT(*) FROM transactions WHERE from_addr = $1 OR to_addr = $1`

	sqlGetTxRefsByAddrPage = `
        SELECT tx_hash, block_number
        FROM transactions
        WHERE from_addr = $1 OR to_addr = $1
        ORDER BY block_number DESC, tx_index DESC
        LIMIT $2 OFFSET $3`

	// sqlRefreshAccountTxStats recomputes tx_nonce and tx_count_sent for a single address.
	// tx_nonce  = nonce of the most recent outgoing tx + 1 (0 if none).
	// tx_count_sent = total outgoing txs from this address.
	sqlRefreshAccountTxStats = `
        UPDATE accounts
        SET
            tx_nonce = COALESCE(
                (SELECT CAST(nonce AS BIGINT) + 1
                 FROM transactions
                 WHERE from_addr = $1
                 ORDER BY block_number DESC, tx_index DESC
                 LIMIT 1),
                0
            ),
            tx_count_sent = (
                SELECT COUNT(*) FROM transactions WHERE from_addr = $1
            )
        WHERE address = $1`
)

// read is the shared read-through pattern for single-record methods.
// 1. Try cache (if enabled). On hit: unmarshal into dest and return nil.
// 2. On miss or disabled: run sqlFn to populate dest from SQL.
// 3. On SQL success: marshal dest → cache.Set (best-effort, errors ignored).
// Time: O(1) — one cache GET + one SQL query on miss
func (r *thebeReader) read(
	ctx context.Context,
	key string,
	ttl time.Duration,
	dest any,
	sqlFn func() error,
) error {
	if r.cache != nil {
		data, err := r.cache.Get(ctx, key)
		if err == nil {
			return json.Unmarshal(data, dest)
		}
		// ErrMiss or any other error → fall through to SQL
	}
	if err := sqlFn(); err != nil {
		return err
	}
	if r.cache != nil {
		if data, err := json.Marshal(dest); err == nil {
			_ = r.cache.Set(ctx, key, data, ttl)
		}
	}
	return nil
}

// scanBlock scans a single block row into rec.
// Shared by GetLatestBlock and GetBlock.
func (r *thebeReader) scanBlock(row *sql.Row, rec *BlockRecord) error {
	var (
		coinbaseNull sql.NullString
		zkvmNull     sql.NullString
		gasLimitStr  string
		gasUsedStr   string
		extraJSON    []byte
	)
	err := row.Scan(
		&rec.BlockNumber,
		&rec.BlockHash,
		&rec.ParentHash,
		&rec.Timestamp,
		&rec.TxsRoot,
		&rec.StateRoot,
		&rec.LogsBloom,
		&coinbaseNull,
		&zkvmNull,
		&gasLimitStr,
		&gasUsedStr,
		&rec.Status,
		&extraJSON,
	)
	if err != nil {
		return err
	}
	rec.CoinbaseAddr = coinbaseNull.String
	rec.ZKVMAddr = zkvmNull.String
	// GasLimit and GasUsed stored as NUMERIC(78,0) → scan as string, parse to uint64.
	// If blank (NULL) leave as zero.
	if gasLimitStr != "" {
		_, _ = fmt.Sscanf(gasLimitStr, "%d", &rec.GasLimit)
	}
	if gasUsedStr != "" {
		_, _ = fmt.Sscanf(gasUsedStr, "%d", &rec.GasUsed)
	}
	_ = json.Unmarshal(extraJSON, &rec.ExtraData)
	return nil
}

// GetLatestBlock returns the most recently appended block.
// Time: O(1) — single row, indexed ORDER BY block_number DESC LIMIT 1
func (r *thebeReader) GetLatestBlock(ctx context.Context) (*BlockRecord, error) {
	var rec BlockRecord
	err := r.read(ctx, LatestBlockKey(), TTLLatestBlock, &rec, func() error {
		return r.scanBlock(r.db.QueryRowContext(ctx, sqlGetLatestBlock), &rec)
	})
	if err != nil {
		return nil, err
	}
	return &rec, nil
}

// GetBlock returns the block with the given block number.
// Time: O(1) — PK lookup
func (r *thebeReader) GetBlock(ctx context.Context, blockNumber uint64) (*BlockRecord, error) {
	var rec BlockRecord
	err := r.read(ctx, BlockKey(blockNumber), TTLBlock, &rec, func() error {
		return r.scanBlock(r.db.QueryRowContext(ctx, sqlGetBlock, blockNumber), &rec)
	})
	if err != nil {
		return nil, err
	}
	return &rec, nil
}

// scanAccount scans a single account row into rec.
func (r *thebeReader) scanAccount(s scanner, rec *AccountRecord) error {
	var metaJSON []byte
	err := s.Scan(
		&rec.Address,
		&rec.DIDAddress,
		&rec.BalanceWei,
		&rec.Nonce,
		&rec.TxNonce,
		&rec.TxCountSent,
		&rec.AccountType,
		&metaJSON,
		&rec.CreatedAt,
		&rec.UpdatedAt,
	)
	if err != nil {
		return err
	}
	_ = json.Unmarshal(metaJSON, &rec.Metadata)
	return nil
}

// GetAccount returns the account with the given address.
// Time: O(1) — PK lookup
// Normalises address to lowercase before querying — Ethereum addresses are
// case-insensitive but stored as lowercase hex in Postgres.
func (r *thebeReader) GetAccount(ctx context.Context, address string) (*AccountRecord, error) {
	addr := strings.ToLower(address)
	var rec AccountRecord
	err := r.read(ctx, AccountKey(addr), TTLAccount, &rec, func() error {
		return r.scanAccount(r.db.QueryRowContext(ctx, sqlGetAccount, addr), &rec)
	})
	if err != nil {
		return nil, err
	}
	return &rec, nil
}

// scanTx scans a single transaction row into rec.
// Accepts the scanner interface so it works with both *sql.Row and *sql.Rows.
func (r *thebeReader) scanTx(s scanner, rec *TransactionRecord) error {
	var (
		toAddrNull     sql.NullString
		chainIDNull    sql.NullString
		accessListJSON []byte
	)
	err := s.Scan(
		&rec.TxHash,
		&rec.BlockNumber,
		&rec.TxIndex,
		&rec.FromAddr,
		&toAddrNull,
		&rec.ValueWei,
		&rec.Nonce,
		&rec.Type,
		&rec.GasLimit,
		&rec.GasPriceWei,
		&rec.MaxFeeWei,
		&rec.MaxPriorityFeeWei,
		&rec.GasFeeWei,
		&rec.Data,
		&accessListJSON,
		&rec.SigV,
		&rec.SigR,
		&rec.SigS,
		&chainIDNull, // P10: chain_id (nullable — "" for pre-change rows / legacy)
	)
	if err != nil {
		return err
	}
	if toAddrNull.Valid {
		rec.ToAddr = &toAddrNull.String
	}
	if chainIDNull.Valid {
		rec.ChainID = chainIDNull.String
	}
	_ = json.Unmarshal(accessListJSON, &rec.AccessList)
	return nil
}

// GetTransaction returns the transaction with the given hash.
// Time: O(1) — PK lookup
func (r *thebeReader) GetTransaction(ctx context.Context, txHash string) (*TransactionRecord, error) {
	var rec TransactionRecord
	err := r.read(ctx, TransactionKey(txHash), TTLTransaction, &rec, func() error {
		return r.scanTx(r.db.QueryRowContext(ctx, sqlGetTransaction, txHash), &rec)
	})
	if err != nil {
		return nil, err
	}
	return &rec, nil
}

// GetLatestTransactionsByAddress returns up to limit transactions involving address,
// ordered by block_number DESC, tx_index DESC.
// Does NOT use read() — returns a slice, not a single record.
// Time: O(limit) — uses composite index idx_txn_from_block_desc / idx_txn_to_block_desc
func (r *thebeReader) GetLatestTransactionsByAddress(ctx context.Context, address string, limit int) ([]*TransactionRecord, error) {
	rows, err := r.db.QueryContext(ctx, sqlGetLatestTxsByAddr, address, limit)
	if err != nil {
		return nil, fmt.Errorf("GetLatestTransactionsByAddress: query: %w", err)
	}
	defer rows.Close()

	var results []*TransactionRecord
	for rows.Next() {
		var rec TransactionRecord
		if err := r.scanTx(rows, &rec); err != nil {
			return nil, fmt.Errorf("GetLatestTransactionsByAddress: scan: %w", err)
		}
		results = append(results, &rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("GetLatestTransactionsByAddress: rows: %w", err)
	}
	return results, nil
}

// GetTransactionsByAddressInRange returns all transactions where address is
// sender or receiver within [fromBlock, toBlock] inclusive, ordered ascending.
// Backed by idx_txn_from_addr_block / idx_txn_to_addr_block composite indexes.
func (r *thebeReader) GetTransactionsByAddressInRange(ctx context.Context, address string, fromBlock, toBlock uint64) ([]*TransactionRecord, error) {
	rows, err := r.db.QueryContext(ctx, sqlGetTxsByAddrInRange, address, fromBlock, toBlock)
	if err != nil {
		return nil, fmt.Errorf("GetTransactionsByAddressInRange: query: %w", err)
	}
	defer rows.Close()

	var results []*TransactionRecord
	for rows.Next() {
		var rec TransactionRecord
		if err := r.scanTx(rows, &rec); err != nil {
			return nil, fmt.Errorf("GetTransactionsByAddressInRange: scan: %w", err)
		}
		results = append(results, &rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("GetTransactionsByAddressInRange: rows: %w", err)
	}
	return results, nil
}

// GetSentTxNonceHighWater returns, over address's outgoing transactions with
// block_number <= atOrBelow, the newest block number and the highest nonce.
// found is false (and err nil) when address sent nothing up to that height.
func (r *thebeReader) GetSentTxNonceHighWater(ctx context.Context, address string, atOrBelow uint64) (uint64, uint64, bool, error) {
	var (
		block    sql.NullInt64
		nonceTxt sql.NullString
	)
	err := r.db.QueryRowContext(ctx, sqlGetSentTxNonceHighWater, address, atOrBelow).Scan(&block, &nonceTxt)
	if err != nil {
		return 0, 0, false, fmt.Errorf("GetSentTxNonceHighWater: query: %w", err)
	}
	if !block.Valid || !nonceTxt.Valid {
		return 0, 0, false, nil
	}
	if block.Int64 < 0 {
		return 0, 0, false, fmt.Errorf("GetSentTxNonceHighWater: negative block %d", block.Int64)
	}
	nonce, err := strconv.ParseUint(nonceTxt.String, 10, 64)
	if err != nil {
		return 0, 0, false, fmt.Errorf("GetSentTxNonceHighWater: nonce %q: %w", nonceTxt.String, err)
	}
	return uint64(block.Int64), nonce, true, nil
}

// GetL1FinalityForBlock returns the most recent L1 finality record covering
// the given L2 block number, or sql.ErrNoRows-wrapped error when the block
// has not yet been committed to L1. Uses the GIN index on block_numbers.
func (r *thebeReader) GetL1FinalityForBlock(ctx context.Context, blockNumber uint64) (*L1FinalityRecord, error) {
	// CodeQL go/incorrect-integer-conversion (alert #15): blockNumber is
	// uint64 but the query parameter below narrows it to int64 with no bound
	// check. A value above MaxInt64 would silently wrap negative and query
	// the wrong row instead of erroring — this is the single sink every
	// caller (Block/Server.go's HTTP param, explorer/utils.go's
	// ConvertStringToUint64, main.go's JMDN_REPROJECT_RANGE parse — all via
	// strconv.ParseUint) eventually reaches, so guarding here protects all
	// of them at once.
	if blockNumber > math.MaxInt64 {
		return nil, fmt.Errorf("GetL1FinalityForBlock: block number %d exceeds int64 range", blockNumber)
	}
	var rec L1FinalityRecord
	var nums pq.Int64Array
	row := r.db.QueryRowContext(ctx, sqlGetL1FinalityForBlock, int64(blockNumber))
	if err := row.Scan(&rec.Confirmation, &rec.L1BlockNumber, &nums); err != nil {
		return nil, fmt.Errorf("GetL1FinalityForBlock(%d): %w", blockNumber, err)
	}
	rec.Confirmation = strings.TrimSpace(rec.Confirmation) // CHAR(66) pads
	rec.BlockNumbers = make([]uint64, len(nums))
	for i, n := range nums {
		rec.BlockNumbers[i] = uint64(n)
	}
	return &rec, nil
}

// GetBlocksByRewardAddress returns blocks in [fromBlock, toBlock] where the
// address is the coinbase or ZKVM (gas fee recipient). Used by historical
// balance reconstruction (eth_getBalance at block N).
func (r *thebeReader) GetBlocksByRewardAddress(ctx context.Context, address string, fromBlock, toBlock uint64) ([]*BlockRecord, error) {
	rows, err := r.db.QueryContext(ctx, sqlGetBlocksByRewardAddr, address, fromBlock, toBlock)
	if err != nil {
		return nil, fmt.Errorf("GetBlocksByRewardAddress: query: %w", err)
	}
	defer rows.Close()

	var results []*BlockRecord
	for rows.Next() {
		var rec BlockRecord
		if err := r.scanBlockRow(rows, &rec); err != nil {
			return nil, fmt.Errorf("GetBlocksByRewardAddress: scan: %w", err)
		}
		results = append(results, &rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("GetBlocksByRewardAddress: rows: %w", err)
	}
	return results, nil
}

// GetBlocksByFeeRecipient returns blocks in [fromBlock, toBlock] whose buddy
// staking-reward split (extra_data.fee_recipients) credits address — i.e. the
// blocks on which the operator's wallet earned a buddy reward. Distinct from
// GetBlocksByRewardAddress (which is coinbase/zkvm). The address is normalized to
// its 40-hex body and matched case-insensitively (common.Address is checksummed
// in the stored JSON). Best-effort/unindexed substring scan — see the SQL note.
func (r *thebeReader) GetBlocksByFeeRecipient(ctx context.Context, address string, fromBlock, toBlock uint64) ([]*BlockRecord, error) {
	needle := feeRecipientNeedle(address)
	if needle == "" {
		return nil, fmt.Errorf("GetBlocksByFeeRecipient: %q is not a valid hex address", address)
	}
	rows, err := r.db.QueryContext(ctx, sqlGetBlocksByFeeRecipient, needle, fromBlock, toBlock)
	if err != nil {
		return nil, fmt.Errorf("GetBlocksByFeeRecipient: query: %w", err)
	}
	defer rows.Close()

	var results []*BlockRecord
	for rows.Next() {
		var rec BlockRecord
		if err := r.scanBlockRow(rows, &rec); err != nil {
			return nil, fmt.Errorf("GetBlocksByFeeRecipient: scan: %w", err)
		}
		results = append(results, &rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("GetBlocksByFeeRecipient: rows: %w", err)
	}
	return results, nil
}

// feeRecipientNeedle reduces an address to its 40-char lowercase hex body (no
// 0x), or "" if it is not exactly 40 hex digits. Stripping to a pure hex body
// makes the ILIKE needle case-insensitive and free of LIKE wildcards.
func feeRecipientNeedle(address string) string {
	s := strings.ToLower(strings.TrimSpace(address))
	s = strings.TrimPrefix(s, "0x")
	if len(s) != 40 {
		return ""
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return ""
		}
	}
	return s
}

// scanZKProof scans a single zk_proofs row into rec.
func (r *thebeReader) scanZKProof(s scanner, rec *ZKProofRecord) error {
	return s.Scan(
		&rec.BlockNumber,
		&rec.ProofHash,
		&rec.StarkProof,
		&rec.Commitment,
	)
}

// GetZKProof returns the ZK proof for the given block number.
// Time: O(1) — PK lookup
func (r *thebeReader) GetZKProof(ctx context.Context, blockNumber uint64) (*ZKProofRecord, error) {
	var rec ZKProofRecord
	err := r.read(ctx, ZKProofKey(blockNumber), TTLZKProof, &rec, func() error {
		return r.scanZKProof(r.db.QueryRowContext(ctx, sqlGetZKProof, blockNumber), &rec)
	})
	if err != nil {
		return nil, err
	}
	return &rec, nil
}

// scanSnapshot scans a single snapshots row into rec.
func (r *thebeReader) scanSnapshot(s scanner, rec *SnapshotRecord) error {
	return s.Scan(
		&rec.BlockNumber,
		&rec.BlockHash,
		&rec.CreatedAt,
	)
}

// GetSnapshot returns the snapshot for the given block number.
// Time: O(1) — PK lookup
func (r *thebeReader) GetSnapshot(ctx context.Context, blockNumber uint64) (*SnapshotRecord, error) {
	var rec SnapshotRecord
	err := r.read(ctx, SnapshotKey(blockNumber), TTLSnapshot, &rec, func() error {
		return r.scanSnapshot(r.db.QueryRowContext(ctx, sqlGetSnapshot, blockNumber), &rec)
	})
	if err != nil {
		return nil, err
	}
	return &rec, nil
}

// GetBlockByHash returns the block with the given block hash. A legacy block
// that repeats an earlier block's transactions has the same hash; the lowest
// block number is returned, so every node answers the same way.
// Time: O(1) — hash-indexed lookup (requires index on block_hash column)
func (r *thebeReader) GetBlockByHash(ctx context.Context, hash string) (*BlockRecord, error) {
	var rec BlockRecord
	err := r.read(ctx, "jmdn:block:hash:"+hash, TTLBlock, &rec, func() error {
		return r.scanBlock(r.db.QueryRowContext(ctx, sqlGetBlockByHash, hash), &rec)
	})
	if err != nil {
		return nil, err
	}
	return &rec, nil
}

// GetBlockHashes returns the BlockHash stored at each of numbers, reading only
// those rows (two columns each). Heights with no block are absent from the map.
// Time: O(len(numbers)) — single WHERE block_number = ANY($1) query.
func (r *thebeReader) GetBlockHashes(ctx context.Context, numbers []uint64) (map[uint64]string, error) {
	out := make(map[uint64]string, len(numbers))
	if len(numbers) == 0 {
		return out, nil
	}
	ids := make([]int64, 0, len(numbers))
	for _, n := range numbers {
		if n > math.MaxInt64 {
			continue // no block can be stored at such a height
		}
		ids = append(ids, int64(n))
	}
	rows, err := r.db.QueryContext(ctx, sqlGetBlockHashes, pq.Array(ids))
	if err != nil {
		return nil, fmt.Errorf("GetBlockHashes: query: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var n int64
		var hash string
		if err := rows.Scan(&n, &hash); err != nil {
			return nil, fmt.Errorf("GetBlockHashes: scan: %w", err)
		}
		out[uint64(n)] = strings.TrimSpace(hash) //nolint:gosec // block_number is a non-negative BIGINT.
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("GetBlockHashes: rows: %w", err)
	}
	return out, nil
}

// GetBlockHashRange returns (block_number, block_hash) of every block in
// [from, to] inclusive, ascending; heights with no block are absent. from > to
// returns an empty result without a query. Heights above math.MaxInt64 cannot
// be stored (BIGINT) and are not sent to Postgres.
// Time: O(to-from+1) — single range scan on the blocks primary key.
func (r *thebeReader) GetBlockHashRange(ctx context.Context, from, to uint64) ([]BlockHashRef, error) {
	if from > to {
		return []BlockHashRef{}, nil
	}
	if from > math.MaxInt64 { // no storable height in range (block_number is BIGINT)
		return []BlockHashRef{}, nil
	}
	fromI64 := int64(from) //nolint:gosec // from <= math.MaxInt64, checked just above.
	toI64 := int64(math.MaxInt64)
	if to <= math.MaxInt64 {
		toI64 = int64(to) //nolint:gosec // to <= math.MaxInt64 in this branch.
	}
	rows, err := r.db.QueryContext(ctx, sqlGetBlockHashRange, fromI64, toI64)
	if err != nil {
		return nil, fmt.Errorf("GetBlockHashRange: query: %w", err)
	}
	defer rows.Close()
	out := make([]BlockHashRef, 0, min(uint64(toI64-fromI64)+1, 64)) //nolint:gosec // toI64 >= fromI64 >= 0.
	for rows.Next() {
		var n int64
		var hash string
		if err := rows.Scan(&n, &hash); err != nil {
			return nil, fmt.Errorf("GetBlockHashRange: scan: %w", err)
		}
		out = append(out, BlockHashRef{BlockNumber: uint64(n), BlockHash: strings.TrimSpace(hash)}) //nolint:gosec // block_number is a non-negative BIGINT.
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("GetBlockHashRange: rows: %w", err)
	}
	return out, nil
}

// BulkGetBlocks returns all blocks in [from, to] inclusive ordered by block_number ASC.
// Time: O(n) where n = to-from+1 — single SQL range scan.
func (r *thebeReader) BulkGetBlocks(ctx context.Context, from, to uint64) ([]*BlockRecord, error) {
	rows, err := r.db.QueryContext(ctx, sqlBulkGetBlocks, from, to)
	if err != nil {
		return nil, fmt.Errorf("BulkGetBlocks: query: %w", err)
	}
	defer rows.Close()

	var results []*BlockRecord
	for rows.Next() {
		var rec BlockRecord
		if err := r.scanBlockRow(rows, &rec); err != nil {
			return nil, fmt.Errorf("BulkGetBlocks: scan: %w", err)
		}
		results = append(results, &rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("BulkGetBlocks: rows: %w", err)
	}
	return results, nil
}

// scanBlockRow scans one blocks row (multi-row *sql.Rows variant of scanBlock).
func (r *thebeReader) scanBlockRow(rows *sql.Rows, rec *BlockRecord) error {
	var (
		coinbaseNull sql.NullString
		zkvmNull     sql.NullString
		gasLimitStr  string
		gasUsedStr   string
		extraJSON    []byte
	)
	if err := rows.Scan(
		&rec.BlockNumber, &rec.BlockHash, &rec.ParentHash, &rec.Timestamp,
		&rec.TxsRoot, &rec.StateRoot, &rec.LogsBloom,
		&coinbaseNull, &zkvmNull,
		&gasLimitStr, &gasUsedStr,
		&rec.Status, &extraJSON,
	); err != nil {
		return err
	}
	rec.CoinbaseAddr = coinbaseNull.String
	rec.ZKVMAddr = zkvmNull.String
	if gasLimitStr != "" {
		_, _ = fmt.Sscanf(gasLimitStr, "%d", &rec.GasLimit)
	}
	if gasUsedStr != "" {
		_, _ = fmt.Sscanf(gasUsedStr, "%d", &rec.GasUsed)
	}
	_ = json.Unmarshal(extraJSON, &rec.ExtraData)
	return nil
}

// GetAccountByDID returns the account matching the given DID or address string.
// Case-insensitive: LOWER(did_address) = LOWER($1) OR LOWER(address) = LOWER($1)
// so callers can pass checksummed, lowercase, or DID format interchangeably.
func (r *thebeReader) GetAccountByDID(ctx context.Context, did string) (*AccountRecord, error) {
	// Normalise cache key to lowercase so checksummed and lowercase inputs share one entry.
	cacheKey := "jmdn:account:did:" + strings.ToLower(did)
	var rec AccountRecord
	err := r.read(ctx, cacheKey, TTLAccount, &rec, func() error {
		return r.scanAccount(r.db.QueryRowContext(ctx, sqlGetAccountByDID, did), &rec)
	})
	if err != nil {
		return nil, err
	}
	return &rec, nil
}

// BulkGetAccounts returns accounts for all given addresses in a single SQL ANY() query.
// Time: O(n) where n = len(addresses) — single SQL ANY() scan.
func (r *thebeReader) BulkGetAccounts(ctx context.Context, addresses []string) ([]*AccountRecord, error) {
	rows, err := r.db.QueryContext(ctx, sqlBulkGetAccounts, pq.Array(addresses))
	if err != nil {
		return nil, fmt.Errorf("BulkGetAccounts: query: %w", err)
	}
	defer rows.Close()

	var results []*AccountRecord
	for rows.Next() {
		var rec AccountRecord
		if err := r.scanAccount(rows, &rec); err != nil {
			return nil, fmt.Errorf("BulkGetAccounts: scan: %w", err)
		}
		results = append(results, &rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("BulkGetAccounts: rows: %w", err)
	}
	return results, nil
}

// ListAccounts returns accounts ordered by creation time. limit <= 0 means no cap.
// Time: O(n) — sequential scan ordered by created_at; n = rows returned.
func (r *thebeReader) ListAccounts(ctx context.Context, limit int) ([]*AccountRecord, error) {
	query := sqlListAccounts
	args := []any{}
	if limit > 0 {
		query += " LIMIT $1"
		args = append(args, limit)
	}

	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("ListAccounts: query: %w", err)
	}
	defer rows.Close()

	var results []*AccountRecord
	for rows.Next() {
		var rec AccountRecord
		if err := r.scanAccount(rows, &rec); err != nil {
			return nil, fmt.Errorf("ListAccounts: scan: %w", err)
		}
		results = append(results, &rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("ListAccounts: rows: %w", err)
	}
	return results, nil
}

// ListAccountsPaginated returns a page of accounts ordered by created_at ASC.
// Used by AccountNonceIterator for cursor-based pagination.
func (r *thebeReader) ListAccountsPaginated(ctx context.Context, limit, offset int) ([]*AccountRecord, error) {
	rows, err := r.db.QueryContext(ctx, sqlListAccountsPaginated, limit, offset)
	if err != nil {
		return nil, fmt.Errorf("ListAccountsPaginated: query: %w", err)
	}
	defer rows.Close()

	var results []*AccountRecord
	for rows.Next() {
		var rec AccountRecord
		if err := r.scanAccount(rows, &rec); err != nil {
			return nil, fmt.Errorf("ListAccountsPaginated: scan: %w", err)
		}
		results = append(results, &rec)
	}
	return results, rows.Err()
}

// ListAccountsAfter returns up to limit accounts strictly after the cursor
// address `after` in canonical (LOWER(address), address) order. after == ""
// starts from the beginning. The next cursor is the last row's Address.
// Time: O(limit) index range scan (idx_accounts_address_lower_leaf).
func (r *thebeReader) ListAccountsAfter(ctx context.Context, after string, limit int) ([]*AccountRecord, error) {
	rows, err := r.db.QueryContext(ctx, sqlListAccountsAfter, after, limit)
	if err != nil {
		return nil, fmt.Errorf("ListAccountsAfter: query: %w", err)
	}
	defer rows.Close()

	var results []*AccountRecord
	for rows.Next() {
		var rec AccountRecord
		if err := r.scanAccount(rows, &rec); err != nil {
			return nil, fmt.Errorf("ListAccountsAfter: scan: %w", err)
		}
		results = append(results, &rec)
	}
	return results, rows.Err()
}

// ListAccountLeavesAfter is ListAccountsAfter reading only the state-fingerprint
// leaf columns: the same rows in the same order for the same cursor and limit.
// The next cursor is the last row's Address.
// Time: O(limit) index-only range scan (idx_accounts_address_lower_leaf).
func (r *thebeReader) ListAccountLeavesAfter(ctx context.Context, after string, limit int) ([]AccountLeafRecord, error) {
	rows, err := r.db.QueryContext(ctx, sqlListAccountLeavesAfter, after, limit)
	if err != nil {
		return nil, fmt.Errorf("ListAccountLeavesAfter: query: %w", err)
	}
	defer rows.Close()

	results := make([]AccountLeafRecord, 0, limit)
	for rows.Next() {
		var rec AccountLeafRecord
		if err := rows.Scan(&rec.Address, &rec.BalanceWei, &rec.TxNonce, &rec.TxCountSent); err != nil {
			return nil, fmt.Errorf("ListAccountLeavesAfter: scan: %w", err)
		}
		results = append(results, rec)
	}
	return results, rows.Err()
}

// CountAccounts returns the total number of accounts via a fast COUNT(*) query.
// Safe to call at any point — does not advance any cursor.
func (r *thebeReader) CountAccounts(ctx context.Context) (uint64, error) {
	var n uint64
	if err := r.db.QueryRowContext(ctx, sqlCountAccounts).Scan(&n); err != nil {
		return 0, fmt.Errorf("CountAccounts: %w", err)
	}
	return n, nil
}

// GetAccountsByNonces batch-fetches accounts whose nonce matches any value in the slice.
// Used by AccountSync to hydrate nonce pages before streaming to the client.
// Time: O(n) — single WHERE nonce = ANY($1) query.
func (r *thebeReader) GetAccountsByNonces(ctx context.Context, nonces []uint64) ([]*AccountRecord, error) {
	if len(nonces) == 0 {
		return nil, nil
	}
	rows, err := r.db.QueryContext(ctx, sqlGetAccountsByNonces, pq.Array(nonces))
	if err != nil {
		return nil, fmt.Errorf("GetAccountsByNonces: query: %w", err)
	}
	defer rows.Close()

	var results []*AccountRecord
	for rows.Next() {
		var rec AccountRecord
		if err := r.scanAccount(rows, &rec); err != nil {
			return nil, fmt.Errorf("GetAccountsByNonces: scan: %w", err)
		}
		results = append(results, &rec)
	}
	return results, rows.Err()
}

// GetTransactionsByBlock returns all transactions in the given block ordered by tx_index ASC.
// Time: O(n) where n = number of transactions in the block.
func (r *thebeReader) GetTransactionsByBlock(ctx context.Context, blockNumber uint64) ([]*TransactionRecord, error) {
	rows, err := r.db.QueryContext(ctx, sqlGetTxsByBlock, blockNumber)
	if err != nil {
		return nil, fmt.Errorf("GetTransactionsByBlock: query: %w", err)
	}
	defer rows.Close()

	var results []*TransactionRecord
	for rows.Next() {
		var rec TransactionRecord
		if err := r.scanTx(rows, &rec); err != nil {
			return nil, fmt.Errorf("GetTransactionsByBlock: scan: %w", err)
		}
		results = append(results, &rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("GetTransactionsByBlock: rows: %w", err)
	}
	return results, nil
}

// GetTransactionsPaginated returns a page of transactions ordered by block_number DESC.
func (r *thebeReader) GetTransactionsPaginated(ctx context.Context, limit, offset int) ([]*TransactionRecord, error) {
	rows, err := r.db.QueryContext(ctx, sqlGetTxsPaginated, limit, offset)
	if err != nil {
		return nil, fmt.Errorf("GetTransactionsPaginated: query: %w", err)
	}
	defer rows.Close()
	var results []*TransactionRecord
	for rows.Next() {
		var rec TransactionRecord
		if err := r.scanTx(rows, &rec); err != nil {
			return nil, fmt.Errorf("GetTransactionsPaginated: scan: %w", err)
		}
		results = append(results, &rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("GetTransactionsPaginated: rows: %w", err)
	}
	return results, nil
}

// CountTransactions returns the total number of transactions in the SQL store.
func (r *thebeReader) CountTransactions(ctx context.Context) (uint64, error) {
	var n uint64
	if err := r.db.QueryRowContext(ctx, sqlCountTransactions).Scan(&n); err != nil {
		return 0, fmt.Errorf("CountTransactions: %w", err)
	}
	return n, nil
}

// CountTransactionsByAddress returns how many transactions name address as
// sender or receiver.
func (r *thebeReader) CountTransactionsByAddress(ctx context.Context, address string) (uint64, error) {
	var n uint64
	if err := r.db.QueryRowContext(ctx, sqlCountTxsByAddr, address).Scan(&n); err != nil {
		return 0, fmt.Errorf("CountTransactionsByAddress: %w", err)
	}
	return n, nil
}

// GetTransactionRefsByAddress returns one page of (tx_hash, block_number)
// for address, newest first. offset/limit follow SQL semantics.
func (r *thebeReader) GetTransactionRefsByAddress(ctx context.Context, address string, limit, offset int) ([]TxRef, error) {
	// Bound limit before it reaches either the SQL LIMIT or the allocation
	// below. Capping only the make() would hide the finding while leaving the
	// denial of service intact, since append grows the slice anyway and
	// Postgres would still be asked for every matching row.
	if limit < 0 {
		limit = 0
	}
	if limit > MaxTxRefPageSize {
		limit = MaxTxRefPageSize
	}
	rows, err := r.db.QueryContext(ctx, sqlGetTxRefsByAddrPage, address, limit, offset)
	if err != nil {
		return nil, fmt.Errorf("GetTransactionRefsByAddress: query: %w", err)
	}
	defer rows.Close()
	out := make([]TxRef, 0, limit)
	for rows.Next() {
		var ref TxRef
		if err := rows.Scan(&ref.TxHash, &ref.BlockNumber); err != nil {
			return nil, fmt.Errorf("GetTransactionRefsByAddress: scan: %w", err)
		}
		out = append(out, ref)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("GetTransactionRefsByAddress: rows: %w", err)
	}
	return out, nil
}

// RefreshAccountTxStats recomputes tx_nonce and tx_count_sent for address from the
// transactions table.  Called after each block is written.
// tx_nonce      = nonce of the most recent outgoing tx + 1 (0 if no txs).
// tx_count_sent = total COUNT of txs where from_addr = address.
func (r *thebeReader) RefreshAccountTxStats(ctx context.Context, address string) error {
	_, err := r.db.ExecContext(ctx, sqlRefreshAccountTxStats, address)
	if err != nil {
		return fmt.Errorf("RefreshAccountTxStats(%s): %w", address, err)
	}
	return nil
}

// sqlGetContractReceipt fetches a contract receipt by tx_hash (PK).
const sqlGetContractReceipt = `
    SELECT tx_hash, block_number, tx_index, status, gas_used, contract_address,
           logs, revert_reason, created_at
    FROM contract_receipts WHERE tx_hash = $1`

// readKV reads from KV store, populates dest via JSON unmarshal.
// No cache for KV reads — BadgerDB is already in-process and fast.
// Time: O(1) — single BadgerDB read
func (r *thebeReader) readKV(key []byte, dest any) error {
	data, err := r.kv.Get(key)
	if err != nil {
		return fmt.Errorf("KV get: %w", err)
	}
	return json.Unmarshal(data, dest)
}

// GetContractCode returns contract bytecode from KV.
// Time: O(1) — KV direct read
func (r *thebeReader) GetContractCode(_ context.Context, address string) (*ContractCodeRecord, error) {
	var rec ContractCodeRecord
	if err := r.readKV(kvCodeKey(address), &rec); err != nil {
		return nil, fmt.Errorf("GetContractCode %s: %w", address, err)
	}
	return &rec, nil
}

// GetContractNonce returns contract nonce from KV (stored as raw big-endian uint64).
// Time: O(1) — KV direct read, nonce stored as raw uint64 big-endian
func (r *thebeReader) GetContractNonce(_ context.Context, address string) (*ContractNonceRecord, error) {
	data, err := r.kv.Get(kvNonceKey(address))
	if err != nil {
		return nil, fmt.Errorf("GetContractNonce %s: %w", address, err)
	}
	return &ContractNonceRecord{Address: address, Nonce: decodeUint64(data)}, nil
}

// GetContractStorage returns a contract storage slot from KV (binary key).
// slot must be exactly 32 bytes (raw, not hex-encoded).
// Time: O(1) — KV direct read (binary key)
func (r *thebeReader) GetContractStorage(_ context.Context, address string, slot []byte) (*ContractStorageRecord, error) {
	addrBytes, err := hexToBytes20(address)
	if err != nil {
		return nil, fmt.Errorf("GetContractStorage: invalid address: %w", err)
	}
	if len(slot) != 32 {
		return nil, fmt.Errorf("GetContractStorage: slot must be 32 bytes, got %d", len(slot))
	}
	var rec ContractStorageRecord
	if err := r.readKV(kvStorageKey(addrBytes, slot), &rec); err != nil {
		return nil, fmt.Errorf("GetContractStorage %s: %w", address, err)
	}
	return &rec, nil
}

// GetContractMeta returns contract deployment metadata from KV.
// Time: O(1) — KV direct read
func (r *thebeReader) GetContractMeta(_ context.Context, address string) (*ContractMetaRecord, error) {
	var rec ContractMetaRecord
	if err := r.readKV(kvMetaKey(address), &rec); err != nil {
		return nil, fmt.Errorf("GetContractMeta %s: %w", address, err)
	}
	return &rec, nil
}

// GetContractReceipt returns the contract receipt for the given tx hash.
// Time: O(1) — SQL PK lookup with read-through cache
func (r *thebeReader) GetContractReceipt(ctx context.Context, txHash string) (*ContractReceiptRecord, error) {
	var rec ContractReceiptRecord
	err := r.read(ctx, ContractReceiptKey(txHash), TTLTransaction, &rec, func() error {
		return r.scanContractReceipt(r.db.QueryRowContext(ctx, sqlGetContractReceipt, txHash), &rec)
	})
	if err != nil {
		return nil, err
	}
	return &rec, nil
}

// IsTxProcessing returns true if txHash has a "-1" in-flight flag in KV.
// A missing key or empty tombstone both return false. Any other read error is
// returned: it does not say the transaction is not in flight.
// Time: O(1) — KV direct read (no SQL, no cache)
func (r *thebeReader) IsTxProcessing(_ context.Context, txHash string) (bool, error) {
	val, err := r.kv.Get(kvTxProcessingKey(txHash))
	if err != nil {
		if errors.Is(err, kv.ErrKeyNotFound) {
			return false, nil
		}
		return false, fmt.Errorf("IsTxProcessing %s: %w", txHash, err)
	}
	// empty tombstone = cleared
	return len(val) > 0, nil
}

// scanContractReceipt scans a single contract_receipts row into rec.
func (r *thebeReader) scanContractReceipt(row *sql.Row, rec *ContractReceiptRecord) error {
	var contractAddrNull sql.NullString
	var logsJSON []byte
	err := row.Scan(
		&rec.TxHash, &rec.BlockNumber, &rec.TxIndex, &rec.Status,
		&rec.GasUsed, &contractAddrNull, &logsJSON, &rec.RevertReason, &rec.CreatedAt,
	)
	if err != nil {
		return err
	}
	if contractAddrNull.Valid {
		rec.ContractAddress = &contractAddrNull.String
	}
	rec.Logs = logsJSON
	return nil
}
