package DB_OPs

// State fingerprint v2, full recompute ("consensus under 5 s" design doc-W5).
// The per-block value is maintained incrementally; this full recompute seeds
// it once and checks it for drift in the background. It reads exactly what
// ComputeAccountStateFingerprintV1 reads (every row of the accounts table,
// then every live contract) and hashes accounts on every CPU core, which the
// order-independent v2 allows.

import (
	"context"
	"fmt"
	"runtime"
	"sync"
	"time"

	"gossipnode/consensushash"
)

// FingerprintV2Stats is what one full v2 recompute cost.
type FingerprintV2Stats struct {
	Accounts  int
	Pages     int
	Read      time.Duration // reading account pages
	Total     time.Duration
	Contracts time.Duration
}

// contractFoldHookV2 adds every live contract to a v2 accumulator; nil when
// contract execution is off (as contractFoldHook for v1).
var contractFoldHookV2 func(*consensushash.LtHash) error

// SetContractFoldHookV2 registers the v2 contract fold (main.go, beside the
// v1 hook).
func SetContractFoldHookV2(fn func(*consensushash.LtHash) error) {
	contractFoldHookV2 = fn
}

// ComputeStateFingerprintV2Full recomputes the v2 accumulator from the whole
// state. Accounts are hashed in parallel; partial accumulators are summed.
func ComputeStateFingerprintV2Full(ctx context.Context) (*consensushash.LtHash, FingerprintV2Stats, error) {
	return computeStateFingerprintV2(ctx, true)
}

// computeStateFingerprintV2 is the full recompute, with or without contracts.
func computeStateFingerprintV2(ctx context.Context, withContracts bool) (*consensushash.LtHash, FingerprintV2Stats, error) {
	start := time.Now()
	var st FingerprintV2Stats

	workers := runtime.NumCPU()
	if workers < 1 {
		workers = 1
	}
	type batch struct{ leaves [][]byte }
	work := make(chan batch, workers)
	partial := make([]consensushash.LtHash, workers)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(acc *consensushash.LtHash) {
			defer wg.Done()
			for b := range work {
				for _, l := range b.leaves {
					acc.Add(l)
				}
			}
		}(&partial[w])
	}

	pages, stop := streamAccountLeafPages(ctx)
	var readErr error
	for p := range pages {
		st.Pages++
		st.Read += p.read
		if p.err != nil {
			readErr = p.err
			break
		}
		leaves := make([][]byte, 0, len(p.leaves))
		for i := range p.leaves {
			leaves = append(leaves, consensushash.AccountLeafBytes(consensushash.AccountLeaf{
				Address:     leafAddress(p.leaves[i].Address),
				Balance:     p.leaves[i].BalanceWei,
				TxNonce:     p.leaves[i].TxNonce,
				TxCountSent: p.leaves[i].TxCountSent,
			}))
		}
		st.Accounts += len(leaves)
		work <- batch{leaves: leaves}
	}
	stop()
	close(work)
	wg.Wait()
	if readErr != nil {
		return nil, st, fmt.Errorf("state fingerprint v2: %w", readErr)
	}

	var acc consensushash.LtHash
	for i := range partial {
		acc.Combine(&partial[i])
	}
	if hook := contractFoldHookV2; hook != nil && withContracts {
		cStart := time.Now()
		if err := hook(&acc); err != nil {
			return nil, st, fmt.Errorf("state fingerprint v2: contract fold: %w", err)
		}
		st.Contracts = time.Since(cStart)
	}
	st.Total = time.Since(start)
	return &acc, st, nil
}
