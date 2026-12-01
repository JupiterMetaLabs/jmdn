// MODULE: DB_OPs/state_fingerprint
// PURPOSE: Deterministic digests of node state, streamed over accounts in
//          ascending key order (the pagination order of
//          ListAccountsPaginatedFrom, identical on every node). Two of them:
//
//   ComputeAccountStateFingerprintV1 — the CONSENSUS fingerprint (audit P2.5):
//     keccak, domain-tagged (consensushash.StateFingerprintV1). Folds every
//     account (address, balance, tx nonce, sent-tx count) and, when EVM
//     contract execution is enabled, every contract (address, nonce, codeHash,
//     storageRoot) via the P4 hook (SetContractFoldHook, main.go). A mismatch
//     against the block-carried value halts the node.
//
//   ComputeAccountStateFingerprint — the operator diff tool: SHA-256 over the
//     same account fields, accounts only, no contracts. For comparing two
//     nodes by hand; not a consensus value.
//
// Volatile local metadata (UpdatedAt, CreatedAt, DID linkage, custom metadata)
// is excluded from both — it may legitimately differ across nodes.

package DB_OPs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"gossipnode/consensushash"
)

// ComputeAccountStateFingerprintV1 is the consensus (audit P2.5) post-apply
// account-state fingerprint: the canonical, domain-tagged keccak digest
// (consensushash.StateFingerprintV1) over every account's consensus-relevant
// fields, streamed in the deterministic ListAccountsPaginatedFrom key order so
// every node at the same height with the same ledger computes the identical hex
// digest. A mismatch between a node's recompute and the block-carried value means
// the ledgers diverged.
//
// Coverage: every account, then — when the P4 contract-fold hook is installed
// (EVM contract execution enabled; main.go) — every contract's (address, nonce,
// codeHash, storageRoot). With the hook unset it is accounts-only. Block apply
// calls it only when contract execution is enabled (Processing.go,
// execbridge.Enabled()), which is also when main.go installs the hook — so in
// production it always includes contracts. O(N) over all accounts and
// contracts per call; make it incremental if N grows large.
func ComputeAccountStateFingerprintV1(ctx context.Context) (string, error) {
	const pageSize = 1000
	f := consensushash.NewStateFingerprinterV1()
	var lastKey []byte
	for {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		default:
		}
		accs, nextKey, err := ListAccountsPaginatedFrom(nil, pageSize, lastKey, "")
		if err != nil {
			return "", fmt.Errorf("state fingerprint v1: page after %q: %w", string(lastKey), err)
		}
		if len(accs) == 0 {
			break
		}
		for _, acc := range accs {
			if acc == nil {
				continue
			}
			f.FoldAccount(consensushash.AccountLeaf{
				Address:     acc.Address.Hex(),
				Balance:     acc.Balance,
				TxNonce:     acc.TxNonce,
				TxCountSent: acc.TxCountSent,
			})
		}
		if nextKey == nil || len(accs) < pageSize {
			break
		}
		lastKey = nextKey
	}

	// P4: after the account pass, fold contract leaves (address, nonce, codeHash,
	// storageRoot) so the fingerprint — and thus the P2.5 halt-on-divergence —
	// covers contract STORAGE too. The hook is installed at startup when contract
	// execution is enabled (evmexec.Register), keeping DB_OPs free of a contractDB
	// import. Nil hook (contracts off) = accounts-only, unchanged.
	if hook := contractFoldHook; hook != nil {
		if err := hook(f); err != nil {
			return "", fmt.Errorf("state fingerprint v1: contract fold: %w", err)
		}
	}

	return f.Sum().Hex(), nil
}

// contractFoldHook, when non-nil, folds every contract into the fingerprint after
// the account pass (audit P4). Installed via SetContractFoldHook at startup so
// DB_OPs does not import DB_OPs/contractDB (avoids an import cycle and keeps the
// account path buildable without the EVM layer).
var contractFoldHook func(*consensushash.StateFingerprinterV1) error

// SetContractFoldHook installs the contract-fold step used by
// ComputeAccountStateFingerprintV1. Call once at startup when contract execution
// is enabled; pass nil to disable (accounts-only fingerprint).
func SetContractFoldHook(fn func(*consensushash.StateFingerprinterV1) error) {
	contractFoldHook = fn
}

// ComputeAccountStateFingerprint hashes every account's consensus-relevant
// fields in ascending key order. Returns the hex digest and the number of
// accounts included.
//
// O(N) over all accounts in pages of pageSize; memory is O(pageSize).
func ComputeAccountStateFingerprint(ctx context.Context) (string, uint64, error) {
	const pageSize = 1000

	h := sha256.New()
	var count uint64
	var lastKey []byte

	for {
		select {
		case <-ctx.Done():
			return "", count, ctx.Err()
		default:
		}

		accs, nextKey, err := ListAccountsPaginatedFrom(nil, pageSize, lastKey, "")
		if err != nil {
			return "", count, fmt.Errorf("state fingerprint: page after %q: %w", string(lastKey), err)
		}
		if len(accs) == 0 {
			break
		}
		for _, acc := range accs {
			if acc == nil {
				continue
			}
			balance := acc.Balance
			if balance == "" {
				balance = "0"
			}
			// Lowercased address keeps the digest independent of checksum
			// casing differences between write paths.
			fmt.Fprintf(h, "%s|%s|%d|%d\n",
				strings.ToLower(acc.Address.Hex()), balance, acc.TxNonce, acc.TxCountSent)
			count++
		}
		if nextKey == nil || len(accs) < pageSize {
			break
		}
		lastKey = nextKey
	}

	return hex.EncodeToString(h.Sum(nil)), count, nil
}
