// MODULE: DB_OPs/historical_nonce.go
// PURPOSE: An account's transaction nonce as of a past block
//          (eth_getTransactionCount with a block number).
//
// SOURCE OF TRUTH: the account's applied TxNonce (account_recon /
// contract_apply: TxNonce = nonce+1 of the last applied outgoing tx; merge_account
// keeps it monotonic). The `transactions` table is a rebuildable projection
// (D-66) and is used only to place the sender's outgoing txs by height.
//
// ALGORITHM:
//   current := applied TxNonce
//   last    := sender's newest outgoing tx at any height
//   CHECK   current == last.nonce+1 (0 when none). If not, re-read both once
//           (a block may have landed between the two reads); if they still
//           disagree, the projection does not match applied state (a lost
//           row, D-64) and history is refused.
//   last.block <= N  → nothing sent after N: nonce(N) = current      (exact)
//   otherwise        → prev := newest outgoing tx at or below N
//                      nonce(N) = prev.nonce+1, or 0 when none
//
// No chain-tip snapshot is involved: "sent after N" is decided from the index,
// so a block landing mid-request cannot make the answer one block too new.
// The caller (eth_getTransactionCount) refuses N above the tip.
//
// Accepted future nonces (Security.go TODO(nonce-gap)) do not break this: the
// applied TxNonce jumps to tx.Nonce+1, which is exactly what prev.nonce+1 reads.
//
// COST: one account read and one or two index probes on
// idx_txn_from_block_desc (twice that on a retried mismatch).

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
// use) as of block atBlock, inclusive. For atBlock at or above the newest
// block that holds a tx from addr, that is the current nonce.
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
		var lastNonce uint64
		lastBlock, lastNonce, found, err = h.GetLastSentTxNonce(ctx, sender, newestHeight)
		if err != nil {
			return 0, fmt.Errorf("GetTxNonceAtBlock: last sent tx: %w", err)
		}
		projected = 0
		if found {
			projected = lastNonce + 1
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

	_, prevNonce, found, err := h.GetLastSentTxNonce(ctx, sender, atBlock)
	if err != nil {
		return 0, fmt.Errorf("GetTxNonceAtBlock: sent tx at block %d: %w", atBlock, err)
	}
	if !found {
		return 0, nil
	}
	return prevNonce + 1, nil
}
