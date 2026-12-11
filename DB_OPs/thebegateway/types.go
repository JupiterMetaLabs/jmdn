// MODULE: DB_OPs/thebegateway/types.go
// PURPOSE: Domain record types — DTOs between JMDN callers and the ThebeDB gateway.
//
// CORE DATA STRUCTURES:
//   - *Record types: plain value structs; fixed size except slices (Payload, BlockNumbers, Metadata)
//   - OutboxEntry: WAL entry; Payload is bounded by JSON-serialized record size (~10KB max)
//
// TO MODIFY BEHAVIOR:
//   - Add field to existing record: add to struct + update apply func in thebeprofile/ + migration
//   - Add new record type: define struct here + add to interfaces.go + implement in thebeprofile/
//
// DO NOT:
//   - Import gossipnode/DB_OPs (cycle risk)
//   - Add business logic to these structs (plain data only)
//
// EXTENSION POINT: new SQL table → new *Record struct here + interface method + apply func

package thebegateway

import "time"

// Namespace identifies which SQL table or KV prefix an OutboxEntry targets.
// OutboxWorker dispatches on Namespace — Method is informational only.
type Namespace string

const (
	NamespaceAccount         Namespace = "account"
	NamespaceBlock           Namespace = "block"
	NamespaceTransaction     Namespace = "tx"
	NamespaceSnapshot        Namespace = "snapshot"
	NamespaceZKProof         Namespace = "zk"
	NamespaceL1Finality      Namespace = "l1_finality"
	NamespaceContractReceipt Namespace = "contract_receipt"
)

// MaxOutboxAttempts is the ceiling for OutboxStore retry loops.
// Entries at or above this count are not retried and left for operator inspection.
//
// 12 attempts with ExponentialBackoff (1,2,4,…,256 s, then capped at 5 min) gives
// ~21 minutes of retries. The previous value (3 → ~7 s total) was too short for
// the apply-path ordering: contract receipts are written while the block is
// still being applied and StoreZKBlock runs only afterwards, so the first
// contract_receipts write ALWAYS fails fk_contract_receipt_block and depends on
// the outbox. Any block that took >7 s to finish applying after the contract tx
// (observed: a 24-tx block on JMDT testnet) lost its receipts permanently.
// Keep in sync with the literal in sqlCreateOutboxIndex (outbox_store.go).
const MaxOutboxAttempts = 12

// AccountRecord maps to the `accounts` SQL table.
// Mirrors DB_OPs.Account fields without importing that package.
type AccountRecord struct {
	Address     string         `json:"address"`       // CHAR(42) — 0x-prefixed hex
	DIDAddress  string         `json:"did_address"`   // TEXT — W3C DID string
	BalanceWei  string         `json:"balance_wei"`   // VARCHAR(30) — decimal string
	Nonce       string         `json:"nonce"`         // VARCHAR(30) — decimal string
	TxNonce     uint64         `json:"tx_nonce"`      // BIGINT — real Ethereum nonce
	TxCountSent uint64         `json:"tx_count_sent"` // BIGINT — analytical tx send count
	AccountType int16          `json:"account_type"`  // SMALLINT — 0=legacy, 1=publickey
	Metadata    map[string]any `json:"metadata"`      // JSONB
	CreatedAt   time.Time      `json:"created_at"`    // TIMESTAMPTZ
	UpdatedAt   time.Time      `json:"updated_at"`    // TIMESTAMPTZ
	// Deleted marks a record that removes the account row (written only by
	// DeleteAccount, when a failed block's rollback removes an account the
	// block created). Omitted from every other record, so their bytes are
	// unchanged.
	Deleted bool `json:"deleted,omitempty"`
}

// AccountLeafRecord is the part of an `accounts` row the P2.5 state
// fingerprint folds (consensushash.AccountLeaf): the canonical address and the
// three consensus fields. Listed by ListAccountLeavesAfter, which reads only
// these columns so the per-block fingerprint scan is an index-only scan.
type AccountLeafRecord struct {
	Address     string // CHAR(42), as stored
	BalanceWei  string // VARCHAR(30), as stored
	TxNonce     uint64 // BIGINT
	TxCountSent uint64 // BIGINT
}

// BlockHashRef is the (height, hash) pair of one `blocks` row, as listed by
// GetBlockHashRange. BlockHash is the stored block_hash text, trimmed.
type BlockHashRef struct {
	BlockNumber uint64 // BIGINT PK
	BlockHash   string // CHAR(66), as stored
}

// BlockRecord maps to the `blocks` SQL table.
// Derived from config.ZKBlock fields.
type BlockRecord struct {
	BlockNumber  uint64         `json:"block_number"`  // BIGINT
	BlockHash    string         `json:"block_hash"`    // CHAR(66) — 0x-prefixed 32-byte hex
	ParentHash   string         `json:"parent_hash"`   // CHAR(66) — maps to ZKBlock.PrevHash
	Timestamp    time.Time      `json:"timestamp"`     // TIMESTAMPTZ
	TxsRoot      string         `json:"txs_root"`      // CHAR(66) — maps to ZKBlock.TxnsRoot
	StateRoot    string         `json:"state_root"`    // CHAR(66)
	LogsBloom    []byte         `json:"logs_bloom"`    // BYTEA
	CoinbaseAddr string         `json:"coinbase_addr"` // CHAR(42)
	ZKVMAddr     string         `json:"zkvm_addr"`     // CHAR(42)
	GasLimit     uint64         `json:"gas_limit"`     // NUMERIC(78,0)
	GasUsed      uint64         `json:"gas_used"`      // NUMERIC(78,0)
	Status       int16          `json:"status"`        // SMALLINT
	ExtraData    map[string]any `json:"extra_data"`    // JSONB
}

// TransactionRecord maps to the `transactions` SQL table.
// Derived from config.Transaction + caller-supplied block context.
// TxRef is a lightweight (block, hash) reference to a transaction, used by
// address-paginated listings that hydrate the full record separately.
type TxRef struct {
	TxHash      string
	BlockNumber uint64
}

type TransactionRecord struct {
	TxHash            string         `json:"tx_hash"`              // CHAR(66)
	BlockNumber       uint64         `json:"block_number"`         // BIGINT
	TxIndex           int16          `json:"tx_index"`             // SMALLINT
	FromAddr          string         `json:"from_addr"`            // CHAR(42)
	ToAddr            *string        `json:"to_addr"`              // CHAR(42) nullable — nil = contract creation
	ValueWei          string         `json:"value_wei"`            // NUMERIC(78,0) as string
	Nonce             string         `json:"nonce"`                // NUMERIC(78,0) as string
	Type              int16          `json:"type"`                 // SMALLINT — 0=Legacy, 1=AccessList, 2=DynamicFee
	GasLimit          string         `json:"gas_limit"`            // VARCHAR(30)
	GasPriceWei       string         `json:"gas_price_wei"`        // VARCHAR(30)
	MaxFeeWei         string         `json:"max_fee_wei"`          // VARCHAR(30)
	MaxPriorityFeeWei string         `json:"max_priority_fee_wei"` // VARCHAR(30)
	GasFeeWei         string         `json:"gas_fee_wei"`          // NUMERIC(78,0) — recorded fee charged to sender (gasLimit × effective price at ingest)
	Data              []byte         `json:"data"`                 // BYTEA
	AccessList        map[string]any `json:"access_list"`          // JSONB
	SigV              uint64         `json:"sig_v"`                // BIGINT — int16 overflows for chainID > 16383 (EIP-155)
	SigR              string         `json:"sig_r"`                // CHAR(66)
	SigS              string         `json:"sig_s"`                // CHAR(66)
	// ChainID is the transaction's chain id (P10 / review). Typed (type-1/2)
	// transactions carry it explicitly and it is NOT derivable from sig_v, so a
	// stored block that dropped it could not recompute its own block/consensus hash
	// (merkle hashBlock folds tx.ChainID). Persisted as a decimal string; "" when a
	// tx carried none (legacy pre-EIP-155). Stored in the nullable chain_id column.
	ChainID string `json:"chain_id"` // VARCHAR(30) nullable — decimal chain id
}

// SnapshotRecord maps to the `snapshots` SQL table.
type SnapshotRecord struct {
	BlockNumber uint64    `json:"block_number"` // BIGINT
	BlockHash   string    `json:"block_hash"`   // CHAR(66)
	CreatedAt   time.Time `json:"created_at"`   // TIMESTAMPTZ — used for LWW conflict resolution on retry
}

// ZKProofRecord maps to the `zk_proofs` SQL table.
// Derived from config.ZKBlock ZK fields.
type ZKProofRecord struct {
	BlockNumber uint64 `json:"block_number"` // BIGINT
	ProofHash   string `json:"proof_hash"`   // CHAR(66)
	StarkProof  []byte `json:"stark_proof"`  // BYTEA
	Commitment  []byte `json:"commitment"`   // BYTEA
}

// L1FinalityRecord maps to the `l1_finality` SQL table.
type L1FinalityRecord struct {
	Confirmation  string         `json:"confirmation"`    // CHAR(66) — 0x-prefixed L1 tx hash
	L1BlockNumber uint64         `json:"l1_block_number"` // Ethereum block containing the L1 tx
	BlockNumbers  []uint64       `json:"block_numbers"`   // BIGINT[] — L2 blocks covered by this commit
	Metadata      map[string]any `json:"metadata"`        // JSONB
}

// ContractCodeRecord — KV PutWorm (immutable after deploy)
type ContractCodeRecord struct {
	Address string `json:"address"` // 0x-prefixed hex
	Code    []byte `json:"code"`    // raw EVM bytecode
}

// ContractNonceRecord — KV PutDerived (incremented per deployment)
type ContractNonceRecord struct {
	Address string `json:"address"`
	Nonce   uint64 `json:"nonce"`
}

// ContractStorageRecord — KV PutDerived (mutable, updated on every SSTORE)
// Merged: slot value + modification metadata in one entry.
// Key uses binary concat: contract:storage: + addr_20_bytes + slot_32_bytes
type ContractStorageRecord struct {
	Address           string `json:"address"`    // 0x-prefixed hex (for logging only — key uses raw bytes)
	Slot              string `json:"slot"`       // 0x-prefixed 32-byte hex
	ValueHash         string `json:"value_hash"` // 0x-prefixed 32-byte hex (Keccak256 of value)
	LastModifiedBlock uint64 `json:"last_modified_block"`
	LastModifiedTx    string `json:"last_modified_tx"` // 0x-prefixed tx hash
	UpdatedAt         int64  `json:"updated_at"`       // Unix nanoseconds
}

// ContractMetaRecord — KV PutWorm (immutable after deploy)
type ContractMetaRecord struct {
	Address      string    `json:"address"`
	CodeHash     string    `json:"code_hash"` // 0x-prefixed keccak256
	CodeSize     int       `json:"code_size"`
	Deployer     string    `json:"deployer"` // 0x-prefixed address
	DeployTxHash string    `json:"deploy_tx_hash"`
	DeployBlock  uint64    `json:"deploy_block"`
	CreatedAt    time.Time `json:"created_at"`
}

// ContractReceiptRecord — SQL via CanonicalRecord (namespace: contract_receipt)
// Maps to contract_receipts table (migration 000002)
type ContractReceiptRecord struct {
	TxHash          string    `json:"tx_hash"`
	BlockNumber     uint64    `json:"block_number"`
	TxIndex         int16     `json:"tx_index"`
	Status          int16     `json:"status"`           // 1=success 0=fail
	GasUsed         string    `json:"gas_used"`         // NUMERIC(78,0) as string
	ContractAddress *string   `json:"contract_address"` // NULL for non-deploys
	Logs            []byte    `json:"logs"`             // raw JSON array
	RevertReason    string    `json:"revert_reason"`
	CreatedAt       time.Time `json:"created_at"`
}

// OutboxEntry is a WAL entry for failed ThebeGateway writes.
// Retried by OutboxWorker with exponential backoff up to MaxOutboxAttempts.
// OutboxWorker dispatches on Namespace. Method is informational only (logging/debugging).
type OutboxEntry struct {
	ID          int64     `json:"id"`
	Namespace   Namespace `json:"namespace"` // dispatch key — use Namespace* constants
	Method      string    `json:"method"`    // informational only — ThebeGateway method name for logs
	Payload     []byte    `json:"payload"`   // JSON-serialized domain record
	Attempts    int       `json:"attempts"`
	NextRetryAt time.Time `json:"next_retry_at"`
	CreatedAt   time.Time `json:"created_at"`
}
