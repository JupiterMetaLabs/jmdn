package contractDB

import (
	"sort"
	"sync"

	"github.com/ethereum/go-ethereum/common"
)

// StateKeyKind is the part of an account a StateKey names.
type StateKeyKind uint8

const (
	StateBalance StateKeyKind = iota + 1
	StateNonce
	// StateCode covers the code, its hash and size, and the self-destructed flag.
	StateCode
	StateSlot
	// StateExistence is whether the account is empty (nonce 0, balance 0, no
	// code), which is all Exist and Empty depend on.
	StateExistence
)

// StateKey names one piece of account state: an account's balance, nonce or
// code, or one storage slot (Slot is set only for StateSlot).
type StateKey struct {
	Addr common.Address
	Kind StateKeyKind
	Slot common.Hash
}

// readSet records every piece of state the EVM read through this ContractDB,
// at the granularity of StateKey. A tx whose reads were not changed by any
// earlier tx executes identically on top of those txs as on the state before
// them; the sequencer relies on this to tell whether its pre-block simulation
// of a tx is exact.
type readSet struct {
	mu   sync.Mutex
	keys map[StateKey]struct{}
}

func (r *readSet) add(k StateKey) {
	r.mu.Lock()
	if r.keys == nil {
		r.keys = make(map[StateKey]struct{})
	}
	r.keys[k] = struct{}{}
	r.mu.Unlock()
}

func (c *ContractDB) readAccount(addr common.Address, kinds ...StateKeyKind) {
	for _, k := range kinds {
		c.reads.add(StateKey{Addr: addr, Kind: k})
	}
}

func (c *ContractDB) readSlot(addr common.Address, key common.Hash) {
	c.reads.add(StateKey{Addr: addr, Kind: StateSlot, Slot: key})
}

// StateReads returns every piece of state the execution read, sorted. Reads
// made in a call frame that was later reverted are included: they still
// decided what the execution did.
func (c *ContractDB) StateReads() []StateKey {
	c.reads.mu.Lock()
	out := make([]StateKey, 0, len(c.reads.keys))
	for k := range c.reads.keys {
		out = append(out, k)
	}
	c.reads.mu.Unlock()
	sortStateKeys(out)
	return out
}

// StateWrites returns every piece of state the execution leaves changed,
// sorted: balances and nonces that differ from the loaded values, code set or
// self-destructed, existence when the account became empty or non-empty,
// and every storage slot written (including one written back
// to its old value, so the set never misses a write).
func (c *ContractDB) StateWrites() []StateKey {
	c.lock.RLock()
	var out []StateKey
	for addr, obj := range c.stateObjects {
		if obj.data.Balance != nil && obj.originAccount.Balance != nil && obj.data.Balance.Cmp(obj.originAccount.Balance) != 0 {
			out = append(out, StateKey{Addr: addr, Kind: StateBalance})
		}
		if obj.data.Nonce != obj.originAccount.Nonce {
			out = append(out, StateKey{Addr: addr, Kind: StateNonce})
		}
		if obj.dirtyCode || obj.suicided {
			out = append(out, StateKey{Addr: addr, Kind: StateCode})
		}
		if obj.dirtyCode || obj.suicided || obj.emptinessChanged() {
			out = append(out, StateKey{Addr: addr, Kind: StateExistence})
		}
		for key := range obj.dirtyStorage {
			out = append(out, StateKey{Addr: addr, Kind: StateSlot, Slot: key})
		}
	}
	c.lock.RUnlock()
	sortStateKeys(out)
	return out
}

func sortStateKeys(ks []StateKey) {
	sort.Slice(ks, func(i, j int) bool {
		a, b := ks[i], ks[j]
		if a.Addr != b.Addr {
			return string(a.Addr[:]) < string(b.Addr[:])
		}
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		return string(a.Slot[:]) < string(b.Slot[:])
	})
}

// emptinessChanged reports whether the account went from empty to non-empty
// or back, given unchanged code (callers check dirtyCode and suicided first).
// An account with code is never empty.
func (s *stateObject) emptinessChanged() bool {
	if len(s.getCode()) > 0 {
		return false
	}
	was := s.originAccount.Nonce == 0 && (s.originAccount.Balance == nil || s.originAccount.Balance.IsZero())
	now := s.data.Nonce == 0 && (s.data.Balance == nil || s.data.Balance.IsZero())
	return was != now
}
