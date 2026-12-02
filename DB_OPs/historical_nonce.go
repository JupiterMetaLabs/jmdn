// MODULE: DB_OPs/historical_nonce.go
// PURPOSE: An account's transaction nonce as of a past block
//          (eth_getTransactionCount with a block number).
//
// SOURCE OF TRUTH: the account's applied TxNonce. Block apply sets it to
// nonce+1 of each applied outgoing tx and merge_account never lets it go
// down, so it is the running maximum: max(sent nonce)+1. The `transactions`
// table is a rebuildable projection (D-66), used only to place the sender's
// outgoing txs by height.
//
// WHY MAX, NOT THE NEWEST ROW: the chain has committed a sender's lower, even
// repeated, nonces after higher ones (mainnet: one sender sent 897 at 2195,
// 897 again at 2196, then 122 at 2202; applied TxNonce 898). The newest row
// would say 123; the maximum says 898, matching applied state. Checked on
// mainnet data (2026-12-01): max(nonce)+1 equals TxNonce for all 229,491
// senders; the newest row's nonce+1 disagreed for 2.
//
// ALGORITHM:
//   current := applied TxNonce
//   hw      := over the sender's outgoing txs at any height: newest block and
//              highest nonce
//   CHECK   current == hw.maxNonce+1 (0 when none). If not, re-read both once
//           (a block may have landed between the two reads); if they still
//           disagree, the projection does not match applied state (a lost
//           row, D-64) and history is refused.
//   hw.lastBlock <= N → nothing sent after N: nonce(N) = current     (exact)
//   otherwise         → prev := highest nonce sent at or below N
//                       nonce(N) = prev+1, or 0 when none
//
// No chain-tip snapshot is involved: "sent after N" is decided from the index,
// so a block landing mid-request cannot make the answer one block too new.
// The caller (eth_getTransactionCount) refuses N above the tip.
//
// COST: one account read and one or two index range scans on
// idx_txn_from_block_desc over the sender's own rows (twice that on a
// retried mismatch).

package DB_OPs

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/ethereum/go-ethereum/common"
)

// newestHeight bounds the "newest tx at any height" probe. BIGINT's maximum:
// lib/pq refuses a uint64 parameter with the high bit set.
const newestHeight = uint64(math.MaxInt64)

// GetTxNonceAtBlock returns addr's transaction nonce (the next nonce it would
// accept: max sent nonce + 1) as of block atBlock, inclusive. For atBlock at or
// above the newest block that holds a tx from addr, that is the current nonce.
func GetTxNonceAtBlock(addr common.Address, atBlock uint64) (uint64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	h, err := getHandle(nil)
	if err != nil {
		return 0, fmt.Errorf("GetTxNonceAtBlock: %w", err)
	}
	sender := addr.Hex() // from_addr is stored checksummed (backend/tx.go)

	var (
		current, projected uint64
		lastBlock          uint64
		found              bool
	)
	for attempt := 0; attempt < 2; attempt++ {
		account, err := GetAccount(nil, addr)
		switch {
		case err == nil:
			current = account.TxNonce
		case IsNotFound(err):
			// Never seen: it has sent nothing at any height.
			return 0, nil
		default:
			return 0, fmt.Errorf("GetTxNonceAtBlock: account: %w", err)
		}
		var maxNonce uint64
		lastBlock, maxNonce, found, err = h.GetSentTxNonceHighWater(ctx, sender, newestHeight)
		if err != nil {
			return 0, fmt.Errorf("GetTxNonceAtBlock: sent txs: %w", err)
		}
		projected = 0
		if found {
			projected = maxNonce + 1
		}
		if projected == current {
			break
		}
	}
	if projected != current {
		return 0, fmt.Errorf("nonce history unavailable for %s: transaction index gives %d, account state %d", sender, projected, current)
	}
	if !found || lastBlock <= atBlock {
		return current, nil
	}

	_, prevNonce, found, err := h.GetSentTxNonceHighWater(ctx, sender, atBlock)
	if err != nil {
		return 0, fmt.Errorf("GetTxNonceAtBlock: sent tx at block %d: %w", atBlock, err)
	}
	if !found {
		return 0, nil
	}
	return prevNonce + 1, nil
}
