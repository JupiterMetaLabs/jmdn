package DB_OPs

import "sync/atomic"

// Store divergence (ThebeDB ErrDiverged). ThebeDB latches the store when a KV
// commit fails after its SQL commit: every later append returns ErrDiverged
// and the store must be rebuilt. main wires the store's check here, so block
// apply, reconciliation and proposing can refuse up front and say why, instead
// of failing write by write.

var storeDivergedFn atomic.Pointer[func() error]

// SetStoreDivergedCheck installs the store's divergence check (thebedb's
// (*ThebeDB).Diverged). nil removes it.
func SetStoreDivergedCheck(fn func() error) {
	if fn == nil {
		storeDivergedFn.Store(nil)
		return
	}
	storeDivergedFn.Store(&fn)
}

// StoreDiverged returns nil while the store is consistent (or no check is
// installed), and an error wrapping thebedb.ErrDiverged once it has latched.
func StoreDiverged() error {
	if p := storeDivergedFn.Load(); p != nil {
		return (*p)()
	}
	return nil
}
