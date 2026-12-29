package DB_OPs

import (
	"errors"
	"time"
)

// Accounts DB key constants

const (
	Prefix    = "address:"
	DIDPrefix = "did:"
)

// Main DB key constants
const (
	DEFAULT_PREFIX_TX      = "tx:"
	PREFIX_BLOCK           = "block:"
	PREFIX_BLOCK_HASH      = "block:hash:"
	DEFAULT_PREFIX_RECEIPT = "receipt:"
)

// LOKI_URL will be set conditionally based on whether Loki is enabled
var LOKI_URL string

// Logging constants
const (
	LOG_FILE        = "ThebeDB.log"
	LOG_DIR         = "logs"
	LOKI_BATCH_SIZE = 128 * 1024
	LOKI_BATCH_WAIT = 1 * time.Second
	LOKI_TIMEOUT    = 5 * time.Second
	KEEP_LOGS       = true
	TOPIC           = "ThebeDB_DBOps"
)

// Custom errors
var (
	ErrEmptyKey        = errors.New("key cannot be empty")
	ErrEmptyBatch      = errors.New("entries map cannot be empty")
	ErrNilValue        = errors.New("value cannot be nil")
	ErrNotFound        = errors.New("key not found")
	ErrConnectionLost  = errors.New("database connection lost")
	ErrPoolClosed      = errors.New("connection pool is closed")
	ErrTokenExpired    = errors.New("authentication token expired")
	ErrNoAvailableConn = errors.New("no available connections in pool")
)

// Transaction lookups by hash (GetTransactionBlock, GetReceiptByHash).
var (
	// ErrTxNotFound means this node's chain store has no transaction with the
	// hash. For GetReceiptByHash it also means the hash is not flagged in
	// flight. An RPC method answers a client's unknown hash this way.
	//
	// The texts callers see are kept as they were: GetTransactionBlock's error
	// reads "GetTransactionBlock: tx not found: <cause>" (the Block API puts it
	// in its 404 body), and GetReceiptByHash's reads "transaction not found".
	ErrTxNotFound = errors.New("tx not found")
	// ErrTxLookupFailed means GetReceiptByHash could not tell whether the
	// transaction exists: a read failed.
	ErrTxLookupFailed = errors.New("transaction lookup failed")

	// errReceiptTxNotFound is ErrTxNotFound in the words GetReceiptByHash has
	// always returned.
	errReceiptTxNotFound error = wordedError{text: "transaction not found", err: ErrTxNotFound}
)

// wordedError is err with its own text, for a sentinel that must keep an
// existing message.
type wordedError struct {
	text string
	err  error
}

func (e wordedError) Error() string { return e.text }
func (e wordedError) Unwrap() error { return e.err }
