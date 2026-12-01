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
//   last    := sender's newest outgoing tx at or below the tip
//   CHECK   current == last.nonce+1 (0 when none). If not, the projection does
//           not match applied state (a lost row, D-64) and history is refused.
//   last.block <= N  → nothing sent after N: nonce(N) = current      (exact)
//   otherwise        → prev := newest outgoing tx at or below N
//                      nonce(N) = prev.nonce+1, or 0 when none
//
// Accepted future nonces (Security.go TODO(nonce-gap)) do not break this: the
// applied TxNonce jumps to tx.Nonce+1, which is exactly what prev.nonce+1 reads.
//
// COST: two index probes on idx_txn_from_block_desc plus one account read.

package DB_OPs

import (
	"context"
	"fmt"
	"time"

	"github.com/ethereum/go-ethereum/common"
)

// GetTxNonceAtBlock returns addr's transaction nonce (the next nonce it would
// use) as of block atBlock, inclusive. atBlock >= tip returns the current nonce.
func GetTxNonceAtBlock(addr common.Address, atBlock uint64) (uint64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	h, err := getHandle(nil)
	if err != nil {
		return 0, fmt.Errorf("GetTxNonceAtBlock: %w", err)
	}
	tip, err := h.GetLatestBlockNumber(ctx)
	if err != nil {
		return 0, fmt.Errorf("GetTxNonceAtBlock: chain tip: %w", err)
	}

	var current uint64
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
	if atBlock >= tip {
		return current, nil
	}

	sender := addr.Hex() // from_addr is stored checksummed (backend/tx.go)
	lastBlock, lastNonce, found, err := h.GetLastSentTxNonce(ctx, sender, tip)
	if err != nil {
		return 0, fmt.Errorf("GetTxNonceAtBlock: last sent tx: %w", err)
	}
	var projected uint64
	if found {
		projected = lastNonce + 1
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
