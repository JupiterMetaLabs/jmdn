package thebegateway

// Account write observer (state fingerprint v2, "consensus under 5 s" design
// doc-W5). The v2 fingerprint is kept up to date incrementally, so it must
// learn about every account write. Every account write and delete in jmdn
// reaches ThebeDB through WriteAccount / DeleteAccount here (including outbox
// retries), so this is where it is observed. An observer that is not set
// costs nothing.

import "sync/atomic"

// AccountWriteObserver is told about every account write before it is
// appended, and about writes that change accounts behind its back.
type AccountWriteObserver interface {
	// BeforeAccountWrite runs before address is written or deleted; the
	// returned function runs after the append returned (success or not).
	BeforeAccountWrite(address string) (after func())
	// MarkDirty reports a change the observer cannot track per account.
	MarkDirty(reason string)
}

var accountObserver atomic.Pointer[AccountWriteObserver]

// SetAccountWriteObserver installs o (nil removes it).
func SetAccountWriteObserver(o AccountWriteObserver) {
	if o == nil {
		accountObserver.Store(nil)
		return
	}
	accountObserver.Store(&o)
}

func observeAccountWrite(address string) func() {
	if p := accountObserver.Load(); p != nil {
		return (*p).BeforeAccountWrite(address)
	}
	return func() {}
}

func markAccountsDirty(reason string) {
	if p := accountObserver.Load(); p != nil {
		(*p).MarkDirty(reason)
	}
}
