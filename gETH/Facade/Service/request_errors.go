package Service

import (
	"database/sql"
	"errors"

	"gossipnode/DB_OPs/logstore"
	"gossipnode/metrics"
)

// These two tell a request this node was right to refuse, logged at DEBUG (at
// logging.level info or lower the RPC access line records the call and its error
// code), from a fault of this node, logged at ERROR so that it can be alerted on.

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
