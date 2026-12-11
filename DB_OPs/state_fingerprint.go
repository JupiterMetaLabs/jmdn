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
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"gossipnode/DB_OPs/thebegateway"
	"gossipnode/consensushash"
)

// ComputeAccountStateFingerprintV1 is the consensus (audit P2.5) post-apply
// account-state fingerprint: the canonical, domain-tagged keccak digest
// (consensushash.StateFingerprintV1) over every account's consensus-relevant
// fields, streamed in the deterministic ListAccountsPaginatedFrom key order (read
// through the leaf-only listing, see ComputeAccountStateFingerprintV1WithStats) so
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
	fp, _, err := ComputeAccountStateFingerprintV1WithStats(ctx)
	return fp, err
}

// FingerprintStats is the cost breakdown of one fingerprint computation. It is
// diagnostic only: it never feeds the digest.
type FingerprintStats struct {
	Accounts     int           // account leaves folded
	Pages        int           // account listing pages (SQL round trips)
	AccountsRead time.Duration // time reading account pages (query, scan)
	AccountsFold time.Duration // time hashing account leaves
	Contracts    time.Duration // contract fold hook (zero when the hook is unset)
}

// ComputeAccountStateFingerprintV1WithStats is ComputeAccountStateFingerprintV1
// plus where its time went. The timing reads the clock once per page and once
// per phase; it never feeds the digest.
//
// Accounts are read with ListAccountLeavesAfter: the leaf columns only, which
// the covering index idx_accounts_address_lower_leaf serves as an index-only
// scan. It returns the same rows, in the same order, page for page, as the
// full-row ListAccountsPaginatedFrom listing this used before (same WHERE,
// ORDER BY, LIMIT, page size and cursor), and each leaf is built from the same
// values: the address through common.HexToAddress, lowercased (FoldAccount
// lowercases anyway, so skipping the EIP-55 checksum changes nothing), the
// stored balance string and the two counters. The digest is therefore
// byte-identical to the full-row scan (TestFingerprintLeafScanMatchesFullRowScan).
// The next page is read while the current one is folded; pages are still
// folded strictly in listing order. AccountsRead and AccountsFold overlap.
func ComputeAccountStateFingerprintV1WithStats(ctx context.Context) (string, FingerprintStats, error) {
	var st FingerprintStats
	f := consensushash.NewStateFingerprinterV1()
	pages, stop := streamAccountLeafPages(ctx)
	defer stop()
	for p := range pages {
		st.Pages++
		st.AccountsRead += p.read
		if p.err != nil {
			return "", st, p.err
		}
		foldStart := time.Now()
		for i := range p.leaves {
			f.FoldAccount(consensushash.AccountLeaf{
				Address:     leafAddress(p.leaves[i].Address),
				Balance:     p.leaves[i].BalanceWei,
				TxNonce:     p.leaves[i].TxNonce,
				TxCountSent: p.leaves[i].TxCountSent,
			})
		}
		st.Accounts += len(p.leaves)
		st.AccountsFold += time.Since(foldStart)
	}

	// P4: after the account pass, fold contract leaves (address, nonce, codeHash,
	// storageRoot) so the fingerprint — and thus the P2.5 halt-on-divergence —
	// covers contract STORAGE too. The hook is installed at startup when contract
	// execution is enabled (evmexec.Register), keeping DB_OPs free of a contractDB
	// import. Nil hook (contracts off) = accounts-only, unchanged.
	if hook := contractFoldHook; hook != nil {
		contractsStart := time.Now()
		err := hook(f)
		st.Contracts = time.Since(contractsStart)
		if err != nil {
			return "", st, fmt.Errorf("state fingerprint v1: contract fold: %w", err)
		}
	}

	return f.Sum().Hex(), st, nil
}

// leafAddress is the fingerprint form of a stored address: the address parsed
// as common.HexToAddress does (the full-row listing's conversion), rendered as
// lowercase 0x-hex. Equal to strings.ToLower(common.HexToAddress(raw).Hex()),
// which is what FoldAccount hashes for the full-row form, without computing
// the EIP-55 checksum (a keccak per account) only to lowercase it away.
func leafAddress(raw string) string {
	a := common.HexToAddress(raw)
	return "0x" + hex.EncodeToString(a[:])
}

// leafPageSize is the page size the full-row fingerprint scan used. The cursor
// compares LOWER(address) only, so page boundaries decide which of two rows
// differing only in letter case a listing would skip (none exist: addresses
// are written in one form); keeping the boundaries keeps the digest identical
// even then.
const leafPageSize = 1000

// accountLeafPage is one listing page, or the error that ended the listing.
type accountLeafPage struct {
	leaves []thebegateway.AccountLeafRecord
	read   time.Duration
	err    error
}

// streamAccountLeafPages lists every account leaf in canonical order, one page
// per receive, reading the next page while the caller folds the current one
// (database and hashing overlap; the order is unchanged). The channel closes
// after the last page or after a page carrying an error. stop must be called
// once: it ends the listing early if the caller stops reading, and returns only
// after the reader goroutine has exited, so no read outlives the caller (block
// apply holds the ThebeDB close gate only for its own duration).
func streamAccountLeafPages(ctx context.Context) (<-chan accountLeafPage, func()) {
	pages := make(chan accountLeafPage, 1)
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer close(pages)
		after := ""
		for {
			var p accountLeafPage
			if err := ctx.Err(); err != nil {
				p.err = err
			} else {
				readStart := time.Now()
				p.leaves, p.err = readAccountLeafPage(after)
				p.read = time.Since(readStart)
				if p.err != nil {
					p.err = fmt.Errorf("state fingerprint v1: page after %q: %w", after, p.err)
				}
			}
			select {
			case pages <- p:
			case <-done:
				return
			}
			if p.err != nil || len(p.leaves) < leafPageSize {
				return
			}
			after = leafAddress(p.leaves[len(p.leaves)-1].Address)
		}
	}()
	return pages, func() {
		close(done)
		wg.Wait()
	}
}

// readAccountLeafPage reads one page on the reader goroutine. A panic in the
// database layer there would otherwise crash the process (callers' recover()
// wrappers run on the apply goroutine, not this one), so it is turned into an
// error page that fails the fingerprint like any other read error.
func readAccountLeafPage(after string) (leaves []thebegateway.AccountLeafRecord, err error) {
	defer func() {
		if r := recover(); r != nil {
			leaves, err = nil, fmt.Errorf("panic while reading accounts: %v", r)
		}
	}()
	return listAccountLeavesAfter(after, leafPageSize)
}

// listAccountLeavesAfter reads one fingerprint page: up to limit leaves after
// the cursor, in canonical order. Same per-page timeout as
// ListAccountsPaginatedFrom.
func listAccountLeavesAfter(after string, limit int) ([]thebegateway.AccountLeafRecord, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	h, err := getHandle(nil)
	if err != nil {
		return nil, fmt.Errorf("listAccountLeavesAfter: %w", err)
	}
	return h.ListAccountLeavesAfter(ctx, after, limit)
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
