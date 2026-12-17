package DB_OPs

// Incremental state fingerprint v2 ("consensus under 5 s" design doc-W5).
//
// The v2 fingerprint is the LtHash of every account leaf plus every live
// contract's leaves (consensushash/lthash.go). Contracts are folded in full
// per block, as v1 does; the accounts part, which is what makes v1 slow
// (every row of the accounts table, every block), is kept up to date here:
//
//   - Every account write and delete goes through thebegateway.WriteAccount /
//     DeleteAccount, which call BeforeAccountWrite. On an account's first
//     write since the last settle, the tracker reads its current leaf (the
//     "old" leaf; absent = none).
//   - Settle (once per block, at the fingerprint step) reads back the current
//     leaf of every touched account (the "new" leaf) and applies new - old to
//     the accumulator. Reading back, rather than trusting what was written,
//     matters: the SQL upsert has a last-write-wins gate and may skip a write.
//   - Writes hold a read lock from the old-leaf read until their append has
//     returned; settle and the full recompute hold the write lock, so no write
//     is half-recorded while they read.
//   - Anything that cannot be followed per account (a failed old-leaf read, a
//     direct SQL rewrite such as RefreshAccountTxStats) marks the tracker
//     dirty, and the next settle recomputes the accounts part in full instead
//     of producing a wrong value. The same full recompute seeds it the first
//     time and after a restart.
//
// Nothing here changes consensus by itself: it is used in shadow mode
// (consensus.state_fingerprint_v2_shadow) until the activation height.

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"gossipnode/DB_OPs/thebegateway"
	"gossipnode/consensushash"
)

// fpV2Tracker keeps the accounts part of the v2 fingerprint.
type fpV2Tracker struct {
	rw sync.RWMutex // writes: RLock from the old-leaf read to append return; settle/seed: Lock

	mu    sync.Mutex
	acc   *consensushash.LtHash // nil until seeded
	old   map[string][][]byte   // lowercase address -> leaves before its first write since the last settle
	dirty string                // non-empty: recompute in full at the next settle, with this reason
	// unseeded counts writes seen before the first seed: a saved snapshot may
	// be restored only if there were none (a full recompute sees them all).
	unseeded int

	// Data sources; replaced in tests.
	readLeaves   func(lowerAddr string) ([]thebegateway.AccountLeafRecord, error)
	fullAccounts func(ctx context.Context) (*consensushash.LtHash, error)
}

func newFPV2Tracker() *fpV2Tracker {
	return &fpV2Tracker{
		old:          map[string][][]byte{},
		readLeaves:   accountLeavesFor,
		fullAccounts: computeAccountsV2Full,
	}
}

// fpV2 is the process-wide tracker, installed by EnableStateFingerprintV2.
var (
	fpV2     *fpV2Tracker
	fpV2Once sync.Once
)

// EnableStateFingerprintV2 installs the tracker as the gateway's account
// write observer. Called once at startup when the v2 fingerprint is in use;
// until then nothing is recorded and account writes cost nothing extra.
func EnableStateFingerprintV2() {
	fpV2Once.Do(func() {
		fpV2 = newFPV2Tracker()
		thebegateway.SetAccountWriteObserver(fpV2)
	})
}

// StateFingerprintV2Enabled reports whether EnableStateFingerprintV2 ran.
func StateFingerprintV2Enabled() bool { return fpV2 != nil }

// BeforeAccountWrite implements thebegateway.AccountWriteObserver.
func (t *fpV2Tracker) BeforeAccountWrite(address string) func() {
	t.rw.RLock()
	a := lowerAddr(address)
	t.mu.Lock()
	_, seen := t.old[a]
	seeded := t.acc != nil
	if !seeded {
		t.unseeded++
	}
	t.mu.Unlock()
	if seeded && !seen {
		leaves, err := t.leavesOf(a)
		t.mu.Lock()
		if err != nil {
			t.dirty = fmt.Sprintf("old leaf of %s unreadable: %v", a, err)
		} else if _, raced := t.old[a]; !raced {
			t.old[a] = leaves
		}
		t.mu.Unlock()
	}
	return t.rw.RUnlock
}

// MarkDirty implements thebegateway.AccountWriteObserver.
func (t *fpV2Tracker) MarkDirty(reason string) {
	t.mu.Lock()
	if t.dirty == "" {
		t.dirty = reason
	}
	t.mu.Unlock()
}

// SettleStats is what one settle did.
type SettleStats struct {
	Touched  int           // accounts settled incrementally
	Full     bool          // the accounts part was recomputed in full
	Reason   string        // why it was recomputed in full ("" if not)
	Duration time.Duration // the whole settle (accounts part)
	// ContractsFull / ContractsReason: the same for the contract part.
	ContractsFull   bool
	ContractsReason string
}

// settle brings the accounts accumulator up to the current state and returns
// a copy of it.
func (t *fpV2Tracker) settle(ctx context.Context) (*consensushash.LtHash, SettleStats, error) {
	t.rw.Lock()
	defer t.rw.Unlock()
	return t.settleLocked(ctx)
}

// settleLocked is settle for a caller that holds t.rw for writing.
func (t *fpV2Tracker) settleLocked(ctx context.Context) (*consensushash.LtHash, SettleStats, error) {
	start := time.Now()
	t.mu.Lock()
	defer t.mu.Unlock()

	var st SettleStats
	if t.acc == nil || t.dirty != "" {
		st.Full, st.Reason = true, t.dirty
		if t.acc == nil {
			st.Reason = "first use (seed)"
		}
		acc, err := t.fullAccounts(ctx)
		if err != nil {
			return nil, st, fmt.Errorf("state fingerprint v2: full recompute: %w", err)
		}
		t.acc, t.dirty, t.old = acc, "", map[string][][]byte{}
		st.Duration = time.Since(start)
		c := *t.acc
		return &c, st, nil
	}

	addrs := make([]string, 0, len(t.old))
	for a := range t.old {
		addrs = append(addrs, a)
	}
	sort.Strings(addrs)
	next := *t.acc
	for _, a := range addrs {
		now, err := t.leavesOf(a)
		if err != nil {
			// Keep the accumulator untouched and recompute next time.
			t.dirty = fmt.Sprintf("new leaf of %s unreadable: %v", a, err)
			return nil, st, fmt.Errorf("state fingerprint v2: read %s: %w", a, err)
		}
		for _, l := range t.old[a] {
			next.Remove(l)
		}
		for _, l := range now {
			next.Add(l)
		}
	}
	*t.acc = next
	t.old = map[string][][]byte{}
	st.Touched = len(addrs)
	st.Duration = time.Since(start)
	c := next
	return &c, st, nil
}

// leavesOf returns the leaves of every accounts row whose lowercase address
// is a (normally one; none when the account does not exist).
func (t *fpV2Tracker) leavesOf(a string) ([][]byte, error) {
	recs, err := t.readLeaves(a)
	if err != nil {
		return nil, err
	}
	out := make([][]byte, 0, len(recs))
	for _, r := range recs {
		out = append(out, accountLeafBytesOf(r))
	}
	return out, nil
}

func accountLeafBytesOf(r thebegateway.AccountLeafRecord) []byte {
	return consensushash.AccountLeafBytes(consensushash.AccountLeaf{
		Address:     leafAddress(r.Address),
		Balance:     r.BalanceWei,
		TxNonce:     r.TxNonce,
		TxCountSent: r.TxCountSent,
	})
}

func lowerAddr(a string) string { return strings.ToLower(strings.TrimSpace(a)) }

// accountLeavesFor reads the leaves of the accounts rows with lowercase
// address a, through the same keyset listing the full fingerprint uses: the
// first rows after the address just below a.
func accountLeavesFor(a string) ([]thebegateway.AccountLeafRecord, error) {
	recs, err := listAccountLeavesAfter(addressJustBelow(a), 2)
	if err != nil {
		return nil, err
	}
	out := recs[:0]
	for _, r := range recs {
		if lowerAddr(r.Address) == a {
			out = append(out, r)
		}
	}
	return out, nil
}

// addressJustBelow returns the largest 0x-hex address string below a, so a
// keyset listing "after" it starts at a. "0x" for the zero address.
func addressJustBelow(a string) string {
	n, ok := new(big.Int).SetString(strings.TrimPrefix(a, "0x"), 16)
	if !ok || n.Sign() == 0 {
		return "0x"
	}
	n.Sub(n, big.NewInt(1))
	return fmt.Sprintf("0x%040x", n)
}

// computeAccountsV2Full is the accounts part of a full v2 recompute.
func computeAccountsV2Full(ctx context.Context) (*consensushash.LtHash, error) {
	acc, _, err := computeStateFingerprintV2(ctx, false)
	return acc, err
}

// ContractsV2 is the incremental contract part of the v2 fingerprint
// (contractDB.ContractsV2Tracker), registered by main.go.
type ContractsV2 interface {
	Settle() (acc *consensushash.LtHash, full bool, reason string, err error)
	Accumulator() *consensushash.LtHash
	// Lock / Unlock hold back every contract-state commit; the *Locked
	// methods require it.
	Lock()
	Unlock()
	SettleLocked() (acc *consensushash.LtHash, full bool, reason string, err error)
	UnseededCommitsLocked() int
	RestoreLocked(acc *consensushash.LtHash)
}

var contractsV2 ContractsV2

// SetContractsV2 registers the incremental contract part. Without it the
// contract part is folded in full every block (contractFoldHookV2).
func SetContractsV2(c ContractsV2) { contractsV2 = c }

// ComputeStateFingerprintV2 returns the current v2 fingerprint: the accounts
// accumulator, settled to the current state, plus the contract part. Call it
// where v1 is computed (after a block's writes, under the apply lock).
func ComputeStateFingerprintV2(ctx context.Context) (common.Hash, SettleStats, error) {
	acc, st, err := settleAllV2(ctx)
	if err != nil {
		return common.Hash{}, st, err
	}
	return acc.Sum(), st, nil
}

// settleAllV2 settles both parts and returns their sum.
func settleAllV2(ctx context.Context) (*consensushash.LtHash, SettleStats, error) {
	if fpV2 == nil {
		return nil, SettleStats{}, fmt.Errorf("state fingerprint v2 is not enabled")
	}
	acc, st, err := fpV2.settle(ctx)
	if err != nil {
		return nil, st, err
	}
	switch {
	case contractsV2 != nil:
		cacc, full, reason, err := contractsV2.Settle()
		if err != nil {
			return nil, st, fmt.Errorf("state fingerprint v2: contracts: %w", err)
		}
		st.ContractsFull, st.ContractsReason = full, reason
		acc.Combine(cacc)
	case contractFoldHookV2 != nil:
		if err := contractFoldHookV2(acc); err != nil {
			return nil, st, fmt.Errorf("state fingerprint v2: contract fold: %w", err)
		}
	}
	return acc, st, nil
}

// fpV2SnapshotKey holds the v2 accumulators saved at a clean shutdown.
const fpV2SnapshotKey = "statefp:v2:snapshot"

// fpV2Snapshot is what is saved at shutdown: both accumulators, stamped with
// the data-complete tip they describe.
type fpV2Snapshot struct {
	TipHeight uint64 `json:"tip_height"`
	TipHash   string `json:"tip_hash"`
	Accounts  []byte `json:"accounts"`
	Contracts []byte `json:"contracts,omitempty"`
}

// currentTip is the data-complete tip and its hash; a seam for tests.
var currentTip = func() (uint64, string, error) {
	tip, err := GetLatestDataCompleteBlock()
	if err != nil {
		return 0, "", err
	}
	if tip == 0 {
		return 0, "", nil
	}
	hdr, err := GetZKBlockHeaderByNumber(tip)
	if err != nil {
		return 0, "", err
	}
	return tip, hdr.BlockHash.Hex(), nil
}

// syncKV is the local key-value store the snapshot lives in; a seam for tests.
var syncKV = func() (redoStore, error) { return getHandle(nil) }

// SaveStateFingerprintV2Snapshot settles both accumulators and saves them,
// stamped with the current tip, so the next start can skip the full
// recompute. Called at shutdown once block applies have stopped
// (closeGated).
//
// It takes both trackers' write locks, so account writes and contract commits
// already in progress finish first, and KEEPS them until the process exits:
// a write that arrives after the save (an outbox retry, a DID registration)
// waits instead of landing unrecorded behind the snapshot. Best-effort: on
// an error nothing is saved and the next start recomputes in full.
func SaveStateFingerprintV2Snapshot(ctx context.Context) error {
	if fpV2 == nil || !fpV2.seeded() || (contractsV2 != nil && contractsV2.Accumulator() == nil) {
		return nil // never seeded: a save would mean a full recompute during shutdown
	}
	fpV2.rw.Lock() // held until exit
	if contractsV2 != nil {
		contractsV2.Lock() // held until exit
	}
	acc, _, err := fpV2.settleLocked(ctx)
	if err != nil {
		return err
	}
	snap := fpV2Snapshot{Accounts: acc.Bytes()}
	if contractsV2 != nil {
		cacc, _, _, err := contractsV2.SettleLocked()
		if err != nil {
			return err
		}
		snap.Contracts = cacc.Bytes()
	}
	if snap.TipHeight, snap.TipHash, err = currentTip(); err != nil {
		return err
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		return err
	}
	h, err := syncKV()
	if err != nil {
		return err
	}
	return h.PutSyncKV(fpV2SnapshotKey, raw)
}

// RestoreStateFingerprintV2Snapshot seeds both accumulators from the snapshot
// saved at the last clean shutdown, and deletes it either way: a snapshot is
// used at most once, so a later crash can never bring back a stale one.
//
// It restores only when nothing could have changed since the save: the tip
// is the one the snapshot describes, and neither tracker has seen a write
// since it was enabled (writes before seeding are otherwise left to the full
// recompute). The check and the restore run under both trackers' write
// locks, so no write slips in between. Call it at startup before anything
// that writes accounts starts (main.go). Returns whether it seeded.
func RestoreStateFingerprintV2Snapshot() (bool, error) {
	if fpV2 == nil {
		return false, nil
	}
	h, err := syncKV()
	if err != nil {
		return false, err
	}
	raw, err := h.GetSyncKV(fpV2SnapshotKey)
	if err != nil || len(raw) == 0 {
		return false, err
	}
	if err := h.PutSyncKV(fpV2SnapshotKey, []byte{}); err != nil {
		return false, fmt.Errorf("state fingerprint v2: delete used snapshot: %w", err)
	}
	var snap fpV2Snapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return false, nil // unreadable: recompute
	}
	acc, err := consensushash.LtHashFromBytes(snap.Accounts)
	if err != nil {
		return false, nil
	}
	var cacc *consensushash.LtHash
	if contractsV2 != nil {
		if cacc, err = consensushash.LtHashFromBytes(snap.Contracts); err != nil {
			return false, nil // saved without a valid contract part: recompute
		}
	}

	fpV2.rw.Lock()
	defer fpV2.rw.Unlock()
	if contractsV2 != nil {
		contractsV2.Lock()
		defer contractsV2.Unlock()
	}
	if fpV2.unseededLocked() > 0 || (contractsV2 != nil && contractsV2.UnseededCommitsLocked() > 0) {
		return false, nil // a write landed before the restore: recompute
	}
	tip, hash, err := currentTip()
	if err != nil || tip != snap.TipHeight || hash != snap.TipHash {
		return false, err // the chain moved since: recompute
	}
	if contractsV2 != nil {
		contractsV2.RestoreLocked(cacc)
	}
	fpV2.restoreLocked(acc)
	return true, nil
}

// unseededLocked is the number of writes seen before the first seed.
func (t *fpV2Tracker) unseededLocked() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.unseeded
}

// seeded reports whether the accounts accumulator holds a value.
func (t *fpV2Tracker) seeded() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.acc != nil
}

// restoreLocked seeds the accounts accumulator; caller holds t.rw.
func (t *fpV2Tracker) restoreLocked(acc *consensushash.LtHash) {
	t.mu.Lock()
	defer t.mu.Unlock()
	c := *acc
	t.acc, t.dirty, t.old = &c, "", map[string][][]byte{}
}

// SeedStateFingerprintV2 runs the first settle: incremental when
// RestoreStateFingerprintV2Snapshot already seeded both parts, a full
// recompute otherwise (account writes wait while it reads the whole state),
// so the first block after start does not pay for it. On error the tracker
// seeds at the next block instead.
func SeedStateFingerprintV2(ctx context.Context) (common.Hash, SettleStats, error) {
	if fpV2 == nil {
		return common.Hash{}, SettleStats{}, fmt.Errorf("state fingerprint v2 is not enabled")
	}
	acc, st, err := settleAllV2(ctx)
	if err != nil {
		fpV2.MarkDirty("seed failed: " + err.Error())
		return common.Hash{}, st, err
	}
	return acc.Sum(), st, nil
}
