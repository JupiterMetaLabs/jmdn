package Service

import (
	"database/sql"
	"errors"

	"gossipnode/DB_OPs"
	"gossipnode/DB_OPs/logstore"
	"gossipnode/metrics"
)

// These tell a request this node was right to refuse, or a hash it rightly
// answers it does not know, logged at DEBUG (at logging.level info or lower the
// RPC access line records the call and its error code), from a fault of this
// node, logged at ERROR so that it can be alerted on.

// logQueryRefused reports whether an eth_getLogs error means the query went over
// the configured limits.
func logQueryRefused(err error) bool {
	return errors.Is(err, logstore.ErrQueryUnbounded) ||
		errors.Is(err, logstore.ErrTooManyResults) ||
		errors.Is(err, logstore.ErrScanBudgetExceeded)
}

// blockAboveTip reports whether err, from reading block num, means only that num
// is above this node's own committed tip. A height at or below it with no row is
// a gap in this node's store, and any other error is a failed read: both are
// faults. If the tip is unknown (0), the miss counts as a fault too.
//
// The tip is the in-memory one behind jmdn_block_height. It must not be read
// from the database here: this runs for every request above the tip on a public
// endpoint, and jmdn has no read cache in front of Postgres.
func blockAboveTip(num uint64, err error) bool {
	if !errors.Is(err, sql.ErrNoRows) {
		return false
	}
	tip := metrics.BlockHeight()
	return tip != 0 && num > tip
}

// txUnknown reports whether a failed eth_getTransactionByHash chain-store
// lookup means only that this node has no transaction with the hash. A
// transaction whose block cannot be read, and any other failed read, are
// faults. With tx_status.pending_tx_by_hash on, TxByHash also weighs how the
// status lookup went (pendingOutcome).
func txUnknown(blockErr error) bool {
	return errors.Is(blockErr, DB_OPs.ErrTxNotFound)
}

// receiptTxUnknown reports whether an eth_getTransactionReceipt error means
// only that the transaction is not in a block here and not flagged in flight:
// a wallet polling for a transaction not yet mined. A failed read wraps
// DB_OPs.ErrTxLookupFailed instead and is a fault.
func receiptTxUnknown(err error) bool {
	return errors.Is(err, DB_OPs.ErrTxNotFound)
}

// blockHashUnknown reports whether err, from reading a block by hash, means
// only that this node has no block with that hash. Any other error is a failed
// read. Unlike a height, a hash cannot be placed against the tip, so a block
// missing from this node's store looks the same here; a missing height is
// logged at ERROR by eth_getBlockByNumber (blockAboveTip).
func blockHashUnknown(err error) bool {
	return errors.Is(err, sql.ErrNoRows)
}
