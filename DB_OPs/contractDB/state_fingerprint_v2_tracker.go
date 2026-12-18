package contractDB

// Incremental contract part of state fingerprint v2 ("consensus under 5 s"
// design doc-W5). The v2 fingerprint adds one leaf per live contract (address,
// nonce, code hash) and one per non-empty storage slot of a live contract
// (FoldAllContractsV2). Folding every slot of every contract each block would
// cost one 8 KiB SHAKE256 per slot, slower than v1's per-slot keccak, so the
// contract part is kept up to date here, like the accounts part
// (DB_OPs/state_fingerprint_v2_tracker.go):
//
//   - Every contract-state write goes through KVStateBatch.Commit (the only
//     writer of contract:code / contract:nonce / contract:storage keys). Before
//     a commit's writes land, the tracker records, for each contract it
//     touches, the contract's old state (live or not, its meta leaf) and the
//     old value of each touched slot.
//   - Settle reads the new state of every touched contract and applies the
//     difference. A contract that stays live changes only its meta leaf and
//     its touched slots; one whose code was deleted loses its meta leaf and
//     every slot leaf; one created (or re-created) gains them all, as v1
//     counts storage only for live contracts.
//   - Commits hold a read lock until their writes are done; settle and the
//     full recompute hold the write lock. A failed read marks it dirty, and
//     the next settle recomputes the contract part in full.

import (
	"bytes"
	"fmt"
	"sync"

	"github.com/JupiterMetaLabs/ThebeDB/pkg/kv"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"gossipnode/consensushash"
)

// contractTouch is one contract (and optionally one slot) a batch writes.
type contractTouch struct {
	addr    common.Address
	slot    common.Hash
	hasSlot bool
}

// contractBefore is a touched contract's state before its first write since
// the last settle.
type contractBefore struct {
	live  bool
	meta  []byte                 // meta leaf when live
	slots map[common.Hash][]byte // touched slot -> old slot leaf (nil = empty)
}

// ContractsV2Tracker keeps the contract part of the v2 fingerprint.
type ContractsV2Tracker struct {
	store kv.Store
	rw    sync.RWMutex

	mu      sync.Mutex
	acc     *consensushash.LtHash
	touched map[common.Address]*contractBefore
	dirty   string
	// unseeded counts commits seen before the first seed (see the accounts
	// tracker): a saved snapshot may be restored only if there were none.
	unseeded int
}

var contractsV2 *ContractsV2Tracker

// EnableContractsV2 starts tracking contract-state writes to store for the
// v2 fingerprint and returns the tracker.
func EnableContractsV2(store kv.Store) *ContractsV2Tracker {
	t := &ContractsV2Tracker{store: store, touched: map[common.Address]*contractBefore{}}
	contractsV2 = t
	return t
}

// beforeCommit records the old state of what a commit touches; the returned
// function runs once its writes are done.
func (t *ContractsV2Tracker) beforeCommit(touches []contractTouch) func() {
	t.rw.RLock()
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.acc == nil {
		t.unseeded++
		return t.rw.RUnlock // not seeded: the seeding recompute reads everything
	}
	for _, tc := range touches {
		b, ok := t.touched[tc.addr]
		if !ok {
			live, meta, err := t.contractMeta(tc.addr)
			if err != nil {
				t.dirty = fmt.Sprintf("old state of contract %s unreadable: %v", tc.addr.Hex(), err)
				continue
			}
			b = &contractBefore{live: live, meta: meta, slots: map[common.Hash][]byte{}}
			t.touched[tc.addr] = b
		}
		if tc.hasSlot {
			if _, seen := b.slots[tc.slot]; !seen {
				leaf, err := t.slotLeaf(tc.addr, tc.slot)
				if err != nil {
					t.dirty = fmt.Sprintf("old slot of contract %s unreadable: %v", tc.addr.Hex(), err)
					continue
				}
				b.slots[tc.slot] = leaf
			}
		}
	}
	return t.rw.RUnlock
}

// MarkDirty forces a full recompute of the contract part at the next settle.
func (t *ContractsV2Tracker) MarkDirty(reason string) {
	t.mu.Lock()
	if t.dirty == "" {
		t.dirty = reason
	}
	t.mu.Unlock()
}

// Settle brings the contract accumulator up to the current state and returns
// a copy, whether it was recomputed in full, and why.
func (t *ContractsV2Tracker) Settle() (acc *consensushash.LtHash, full bool, reason string, err error) {
	t.rw.Lock()
	defer t.rw.Unlock()
	return t.SettleLocked()
}

// Lock holds back every contract-state commit until Unlock. Used to save and
// restore the shutdown snapshot with no commit in between.
func (t *ContractsV2Tracker) Lock() { t.rw.Lock() }

// Unlock releases Lock.
func (t *ContractsV2Tracker) Unlock() { t.rw.Unlock() }

// UnseededCommitsLocked is the number of commits seen before the first seed.
// Caller holds Lock.
func (t *ContractsV2Tracker) UnseededCommitsLocked() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.unseeded
}

// SettleLocked is Settle for a caller that holds Lock.
func (t *ContractsV2Tracker) SettleLocked() (acc *consensushash.LtHash, full bool, reason string, err error) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.acc == nil || t.dirty != "" {
		reason = t.dirty
		if t.acc == nil {
			reason = "first use (seed)"
		}
		var fresh consensushash.LtHash
		if err := FoldAllContractsV2(t.store, &fresh); err != nil {
			return nil, true, reason, err
		}
		t.acc, t.dirty, t.touched = &fresh, "", map[common.Address]*contractBefore{}
		c := fresh
		return &c, true, reason, nil
	}

	next := *t.acc
	for addr, b := range t.touched {
		if err := t.applyContract(&next, addr, b); err != nil {
			t.dirty = fmt.Sprintf("new state of contract %s unreadable: %v", addr.Hex(), err)
			return nil, false, "", err
		}
	}
	*t.acc = next
	t.touched = map[common.Address]*contractBefore{}
	c := next
	return &c, false, "", nil
}

// applyContract applies one touched contract's change to acc.
func (t *ContractsV2Tracker) applyContract(acc *consensushash.LtHash, addr common.Address, b *contractBefore) error {
	live, meta, err := t.contractMeta(addr)
	if err != nil {
		return err
	}
	switch {
	case b.live && live:
		acc.Update(b.meta, meta)
		for slot, old := range b.slots {
			now, err := t.slotLeaf(addr, slot)
			if err != nil {
				return err
			}
			acc.Update(old, now)
		}
	case b.live && !live:
		// Deleted: remove the old meta and every slot as it was before.
		acc.Remove(b.meta)
		return t.forEachSlotBefore(addr, b, func(leaf []byte) { acc.Remove(leaf) })
	case !b.live && live:
		// Created or re-created: add the meta and every current slot.
		acc.Add(meta)
		return t.scanSlots(addr, func(_ common.Hash, leaf []byte) { acc.Add(leaf) })
	}
	return nil
}

// forEachSlotBefore calls fn with every slot leaf the contract had before its
// first write since the last settle: touched slots from b, the others as
// they are now (untouched, so unchanged).
func (t *ContractsV2Tracker) forEachSlotBefore(addr common.Address, b *contractBefore, fn func([]byte)) error {
	for _, old := range b.slots {
		if old != nil {
			fn(old)
		}
	}
	return t.scanSlots(addr, func(slot common.Hash, leaf []byte) {
		if _, touched := b.slots[slot]; !touched {
			fn(leaf)
		}
	})
}

// contractMeta reads whether addr is a live contract and its meta leaf.
func (t *ContractsV2Tracker) contractMeta(addr common.Address) (bool, []byte, error) {
	code, err := t.store.Get(kvKeyCode(addr))
	if err != nil && !isKVNotFound(err) {
		return false, nil, err
	}
	if len(code) == 0 {
		return false, nil, nil
	}
	nonce, err := readContractNonce(t.store, addr)
	if err != nil {
		return false, nil, err
	}
	return true, consensushash.ContractMetaLeafBytes(consensushash.ContractMetaLeaf{
		Address:  addr.Hex(),
		Nonce:    nonce,
		CodeHash: crypto.Keccak256Hash(code),
	}), nil
}

// slotLeaf reads one slot's leaf (nil when empty).
func (t *ContractsV2Tracker) slotLeaf(addr common.Address, slot common.Hash) ([]byte, error) {
	v, err := t.store.Get(kvKeyStorage(addr, slot))
	if err != nil && !isKVNotFound(err) {
		return nil, err
	}
	if len(v) == 0 {
		return nil, nil
	}
	return consensushash.StorageSlotLeafBytes(addr.Hex(), slot, common.HexToHash(string(v))), nil
}

// scanSlots calls fn for every non-empty slot of addr.
func (t *ContractsV2Tracker) scanSlots(addr common.Address, fn func(common.Hash, []byte)) error {
	prefix := kvStoragePrefix(addr)
	return t.store.ScanPrefix(prefix, func(k, v []byte) error {
		if len(v) == 0 || !bytes.HasPrefix(k, prefix) {
			return nil
		}
		slot := common.HexToHash(string(k[len(prefix):]))
		fn(slot, consensushash.StorageSlotLeafBytes(addr.Hex(), slot, common.HexToHash(string(v))))
		return nil
	})
}

// Accumulator returns a copy of the settled contract accumulator (nil if not
// seeded), for saving at shutdown.
func (t *ContractsV2Tracker) Accumulator() *consensushash.LtHash {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.acc == nil {
		return nil
	}
	c := *t.acc
	return &c
}

// RestoreLocked seeds the tracker from a saved accumulator (boot, clean
// shutdown). Caller holds Lock.
func (t *ContractsV2Tracker) RestoreLocked(acc *consensushash.LtHash) {
	t.mu.Lock()
	defer t.mu.Unlock()
	c := *acc
	t.acc, t.dirty, t.touched = &c, "", map[common.Address]*contractBefore{}
}
