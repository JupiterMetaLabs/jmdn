package locking

import (
	"encoding/json"
	"fmt"
	"strconv"
	"sync"
)

// The rule a committee member applies before it signs, at one height. The
// first period of a height is 0 (messaging.ProposerPeriods starts there).
//
//   - PREPARE(p, X): not timed out at p; nothing else prepared at p; for p > 0
//     a verified TC(p-1) whose highest prepare certificate (if any) names X;
//     and if this member is locked on another block, that certificate is
//     above its lock.
//
// X, the value the rule protects, is the BlockHash: the transactions and
// header. The same block proposed again at a later period has the same
// BlockHash but a new ConsensusHash (Period is in it), so locks and the value
// rule compare BlockHash, while "one block per period" compares the full
// identity BlockID(BlockHash, ConsensusHash).
//   - COMMIT(p, X): a verified PQC(p, X); not timed out at p; nothing else
//     committed at p. Locks on (p, X) - durably, before the signature exists.
//   - TIMEOUT(p): for p > 0 only with a verified TC(p-1). Reports the higher
//     of its lock and that certificate's highest prepare certificate. Once per
//     period; after it, nothing more is signed at p.
//
// The TC(p-1) requirement on TIMEOUT is not in the first draft of
// docs/finality.md §4.2. Without it a sequencer can form TC(p) from members
// of C[p] who never saw period p-1's lock, then propose another block at p+1
// (TLA+ model PaperLocking.tla, run A0_no_tc_chain_pool5; earlier cited as
// JMDNLocking.tla, counterexample L0). With it, every timeout
// certificate after a commit carries that commit's prepare certificate.

// Refusal says why the ledger refused to sign.
type Refusal uint8

const (
	None        Refusal = iota // not refused
	Conflict                   // another block already prepared or committed at this period
	TimedOut                   // this member already timed out of this period
	Locked                     // locked on another block, and nothing justifies leaving it
	Unjustified                // p > 0 without a timeout certificate for p-1, or the value rule fails
	Committed                  // the height is at or below this node's committed tip
	Unavailable                // the durable store could not be read or written: fail closed
	LockedAbove                // locked at a later period than the one asked to time out of
)

func (r Refusal) String() string {
	switch r {
	case Conflict:
		return "conflict"
	case TimedOut:
		return "timed_out"
	case Locked:
		return "locked"
	case Unjustified:
		return "unjustified"
	case Committed:
		return "height_committed"
	case Unavailable:
		return "ledger_unavailable"
	case LockedAbove:
		return "locked_above_period"
	default:
		return "none"
	}
}

// Lock is the prepare certificate a member committed on. Block is its
// BlockHash.
type Lock struct {
	Period uint64 `json:"period"`
	Block  string `json:"block"`
	PQC    *PQC   `json:"pqc"`
}

// higher returns the prepare certificate with the higher period (nil is the
// lowest).
func higher(a, b *PQC) *PQC {
	if a == nil {
		return b
	}
	if b != nil && b.Period > a.Period {
		return b
	}
	return a
}

// CheckPrepare applies the prepare rule to a proposal with BlockHash
// blockHash. tcHigh is the verified highest prepare certificate of tc (nil if
// none); tc is nil only at period 0.
func CheckPrepare(lock *Lock, period uint64, blockHash string, tc *TC, tcHigh *PQC) Refusal {
	if period == 0 {
		// No timeout certificate precedes period 0. A lock here can only be on
		// a block with a prepare certificate at period 0, so another block at
		// period 0 can never gather one: refuse it rather than sign in vain.
		if lock != nil && !SameBlockHash(lock.Block, blockHash) {
			return Locked
		}
		return None
	}
	if tc == nil || tc.Period != period-1 {
		return Unjustified
	}
	if tcHigh != nil && !SameBlockHash(tcHigh.BlockHash, blockHash) {
		return Unjustified
	}
	if lock != nil && !SameBlockHash(lock.Block, blockHash) && (tcHigh == nil || tcHigh.Period <= lock.Period) {
		return Locked
	}
	return None
}

// Store persists ledger records. Get returns nil or an empty value for an
// absent key. Same shape as roundlock.Store.
type Store interface {
	Get(key string) ([]byte, error)
	Put(key string, value []byte) error
}

// timeoutRecord is what a member reported when it timed out of a period.
type timeoutRecord struct {
	High *PQC `json:"high,omitempty"`
}

// heightRecord is one height's signing record, stored as one value.
type heightRecord struct {
	Prepared  map[string]string        `json:"prepared,omitempty"`  // period -> block
	Committed map[string]string        `json:"committed,omitempty"` // period -> block
	TimedOut  map[string]timeoutRecord `json:"timed_out,omitempty"` // period -> report
	Lock      *Lock                    `json:"lock,omitempty"`
}

func newRecord() *heightRecord {
	return &heightRecord{
		Prepared:  map[string]string{},
		Committed: map[string]string{},
		TimedOut:  map[string]timeoutRecord{},
	}
}

func (r *heightRecord) clone() *heightRecord {
	c := newRecord()
	for k, v := range r.Prepared {
		c.Prepared[k] = v
	}
	for k, v := range r.Committed {
		c.Committed[k] = v
	}
	for k, v := range r.TimedOut {
		c.TimedOut[k] = v
	}
	if r.Lock != nil {
		l := *r.Lock
		c.Lock = &l
	}
	return c
}

func pkey(p uint64) string { return strconv.FormatUint(p, 10) }

// commitMargin is how many heights below the committed tip keep their
// records; the same belt-and-braces margin as roundlock.
const commitMargin = 16

// Ledger is a committee member's durable signing record under the locking
// rule. With a Store, every change is written before the signature it allows
// is granted, and a height is read back the first time it is touched after a
// restart, so a restart cannot unlock a member or let it sign twice. A store
// failure refuses (Unavailable).
type Ledger struct {
	mu            sync.Mutex
	heights       map[uint64]*heightRecord
	loaded        map[uint64]bool
	onDisk        map[uint64]bool
	committed     uint64
	haveCommitted bool
	swept         bool
	store         Store
	prefix        string

	// withoutTimeoutChain drops the TC(p-1) requirement on TIMEOUT: the rule as
	// first drafted. Tests only, so the safety test can show its search
	// finds the counterexample that requirement closes. Never set in production.
	withoutTimeoutChain bool
}

// NewLedger returns an empty in-memory ledger.
func NewLedger() *Ledger {
	return &Ledger{heights: map[uint64]*heightRecord{}, loaded: map[uint64]bool{}, onDisk: map[uint64]bool{}}
}

// Default is the process-wide ledger.
var Default = NewLedger()

// SetStore makes the ledger durable under prefix. Call once at startup,
// before any signing.
func (l *Ledger) SetStore(store Store, prefix string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.store, l.prefix = store, prefix
}

func (l *Ledger) key(h uint64) string { return l.prefix + strconv.FormatUint(h, 10) }

// recordLocked returns height's record, reading it from the store the first
// time. Caller holds l.mu.
func (l *Ledger) recordLocked(h uint64) (*heightRecord, error) {
	if rec, ok := l.heights[h]; ok && (l.store == nil || l.loaded[h]) {
		return rec, nil
	}
	rec := newRecord()
	if l.store != nil {
		raw, err := l.store.Get(l.key(h))
		if err != nil {
			return nil, fmt.Errorf("locking: read height %d: %w", h, err)
		}
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, rec); err != nil {
				return nil, fmt.Errorf("locking: decode height %d: %w", h, err)
			}
			if rec.Prepared == nil {
				rec.Prepared = map[string]string{}
			}
			if rec.Committed == nil {
				rec.Committed = map[string]string{}
			}
			if rec.TimedOut == nil {
				rec.TimedOut = map[string]timeoutRecord{}
			}
			l.onDisk[h] = true
		}
		l.loaded[h] = true
	}
	l.heights[h] = rec
	return rec, nil
}

// commitLocked writes next as height's record and installs it. On a write
// failure nothing changes. Caller holds l.mu.
func (l *Ledger) commitLocked(h uint64, next *heightRecord) error {
	if l.store != nil {
		raw, err := json.Marshal(next)
		if err != nil {
			return fmt.Errorf("locking: encode height %d: %w", h, err)
		}
		if err := l.store.Put(l.key(h), raw); err != nil {
			return fmt.Errorf("locking: write height %d: %w", h, err)
		}
		l.onDisk[h] = true
	}
	l.heights[h] = next
	return nil
}

// begin returns height's record for a decision, or the refusal that applies
// before any rule is checked. Caller holds l.mu.
func (l *Ledger) begin(h uint64) (*heightRecord, Refusal) {
	if l.haveCommitted && h <= l.committed {
		return nil, Committed
	}
	rec, err := l.recordLocked(h)
	if err != nil {
		return nil, Unavailable
	}
	return rec, None
}

// Prepare records that this member is about to sign PREPARE for the block
// (blockHash, consensusHash) at (h, p). tc must be verified (VerifyTC) with
// highest prepare certificate tcHigh; tc is nil only at p = 0. Signing the
// block already prepared at (h, p) is allowed again (idempotent).
func (l *Ledger) Prepare(h, p uint64, blockHash, consensusHash string, tc *TC, tcHigh *PQC) Refusal {
	block := BlockID(blockHash, consensusHash)
	l.mu.Lock()
	defer l.mu.Unlock()
	rec, r := l.begin(h)
	if r != None {
		return r
	}
	if _, out := rec.TimedOut[pkey(p)]; out {
		return TimedOut
	}
	if prev, ok := rec.Prepared[pkey(p)]; ok {
		if prev == block {
			return None
		}
		return Conflict
	}
	if tc != nil && tc.Height != h {
		return Unjustified
	}
	if r := CheckPrepare(rec.Lock, p, blockHash, tc, tcHigh); r != None {
		return r
	}
	next := rec.clone()
	next.Prepared[pkey(p)] = block
	if err := l.commitLocked(h, next); err != nil {
		return Unavailable
	}
	return None
}

// Commit records that this member is about to sign COMMIT for pqc's block at
// (h, p), and locks on it. pqc must be verified (VerifyPQC) and be for (h, p).
// The lock is on disk before Commit returns None.
func (l *Ledger) Commit(h, p uint64, pqc *PQC) Refusal {
	if pqc == nil || pqc.Height != h || pqc.Period != p {
		return Unjustified
	}
	block := pqc.BlockID()
	l.mu.Lock()
	defer l.mu.Unlock()
	rec, r := l.begin(h)
	if r != None {
		return r
	}
	if _, out := rec.TimedOut[pkey(p)]; out {
		return TimedOut
	}
	if prev, ok := rec.Committed[pkey(p)]; ok {
		if prev == block {
			return None
		}
		return Conflict
	}
	next := rec.clone()
	next.Committed[pkey(p)] = block
	if next.Lock == nil || p > next.Lock.Period {
		next.Lock = &Lock{Period: p, Block: norm(pqc.BlockHash), PQC: pqc}
	}
	if err := l.commitLocked(h, next); err != nil {
		return Unavailable
	}
	return None
}

// Timeout records that this member is about to sign TIMEOUT for (h, p) and
// returns the prepare certificate it must report (nil = none). For p > 0, tc
// must be a verified TC(h, p-1) with highest prepare certificate tcHigh. A
// repeated call returns the report recorded the first time.
func (l *Ledger) Timeout(h, p uint64, tc *TC, tcHigh *PQC) (*PQC, Refusal) {
	l.mu.Lock()
	defer l.mu.Unlock()
	rec, r := l.begin(h)
	if r != None {
		return nil, r
	}
	if prev, out := rec.TimedOut[pkey(p)]; out {
		return prev.High, None
	}
	if p > 0 && !l.withoutTimeoutChain && (tc == nil || tc.Height != h || tc.Period != p-1) {
		return nil, Unjustified
	}
	if rec.Lock != nil && rec.Lock.Period > p {
		// A timeout of p must report a certificate at or below p, and this
		// member's highest is above it, so any timeout it signed would never
		// count. Refuse without recording, so a later request for a period
		// at or above the lock is still answered. Refusing to sign is always
		// safe.
		return nil, LockedAbove
	}
	var report *PQC
	if rec.Lock != nil {
		report = rec.Lock.PQC
	}
	if p > 0 && tc != nil {
		report = higher(report, tcHigh)
	}
	next := rec.clone()
	next.TimedOut[pkey(p)] = timeoutRecord{High: report}
	if err := l.commitLocked(h, next); err != nil {
		return nil, Unavailable
	}
	return report, None
}

// LockAt returns this member's lock at height h (nil if none). A store read
// error returns nil and the error.
func (l *Ledger) LockAt(h uint64) (*Lock, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	rec, err := l.recordLocked(h)
	if err != nil {
		return nil, err
	}
	if rec.Lock == nil {
		return nil, nil
	}
	lk := *rec.Lock
	return &lk, nil
}

// ForgetThrough records that height is committed locally: from then on every
// height at or below it is refused, and records commitMargin or more below it
// are dropped, from memory and (best effort) from the store. A stored record
// left behind is never consulted again, because the height is refused before
// the store is read. The tip only moves up.
func (l *Ledger) ForgetThrough(height uint64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.haveCommitted && height <= l.committed {
		return
	}
	l.committed, l.haveCommitted = height, true
	if l.store != nil && !l.swept {
		// First tip since start: records written before a restart are not in
		// onDisk. They sit near the old tip, which the first tip reported after
		// start (the recovered local tip) is at or just above, so find the ones
		// around it and let the loop below drop them as the floor passes.
		l.swept = true
		lo := uint64(0)
		if height > 2*commitMargin {
			lo = height - 2*commitMargin
		}
		for h := lo; h <= height+commitMargin; h++ {
			if l.onDisk[h] {
				continue
			}
			if raw, err := l.store.Get(l.key(h)); err == nil && len(raw) > 0 {
				l.onDisk[h] = true
			}
		}
	}
	if height < commitMargin {
		return
	}
	floor := height - commitMargin
	for h := range l.heights {
		if h <= floor {
			delete(l.heights, h)
			delete(l.loaded, h)
		}
	}
	for h := range l.onDisk {
		if h <= floor {
			if l.store != nil {
				_ = l.store.Put(l.key(h), nil)
			}
			delete(l.onDisk, h)
		}
	}
}
