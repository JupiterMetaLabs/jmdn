package shutdown

import (
	"fmt"
	"os"
	"sync"
	"time"
)

// Closers release the node's long-lived resources (ThebeDB / Badger, Postgres
// pools, the outbox worker, the libp2p host) at shutdown.
//
// Why this exists: main.go used to release them with `defer`. main() never
// returns while the node runs (it parks in select {}), and the process ends
// through os.Exit or a supervisor SIGKILL, neither of which runs deferred
// calls. So none of them was ever closed: Badger ran crash recovery on every
// start, and Postgres / P2P connections were cut instead of closed.
//
// Closers run in REVERSE registration order (last registered, first closed),
// like defer. Resources are created in dependency order, so this closes a user
// before what it uses (outbox worker before ThebeDB, ThebeDB before the pools).
//
// Each closer runs at most once, however many times RunClosers is called, so
// main can both register a closer and `defer RunClosers()` for the normal
// return path without double-closing.

// DefaultCloserTimeout bounds one closer when Register is given timeout <= 0.
const DefaultCloserTimeout = 3 * time.Second

// closersBudget bounds RunClosers as a whole. Before the closers, Shutdown
// spends ~0.4s on flush sleeps, up to earlyClosersBudget (5s) on the early
// phase and up to gracefulShutdownTimeout (10s) on GRO. Every trigger sets a
// deadline 2s inside its 25s watchdog (SetDeadline), so in the worst case the
// closers get what is left of that deadline (at least ~7.6s) rather than the
// full 13s; usually the early phase and GRO take far less. Best-effort actions
// (RegisterBestEffort, e.g. the profiler) run concurrently and use none of
// these budgets.
//
// The budget is also capped by SetDeadline: RunClosers never runs past the
// deadline main sets when the signal arrives, so the watchdog's os.Exit cannot
// land in the middle of a closer (ThebeDB's Badger Close in particular). A
// closer with no time left is skipped and logged instead.
//
// A closer that is started but runs past its own limit (or the time left) is
// abandoned, and the process exits after the remaining steps. This is
// deliberate: a ThebeDB Close given 6s of its 10s usually finishes, and if it
// does not, being cut mid-close leaves Badger exactly as not closing it would
// (recovery on the next start), so starting it is never worse than skipping.
const closersBudget = 13 * time.Second

var (
	deadlineMu sync.Mutex
	deadline   time.Time
)

// SetDeadline sets the time by which RunClosers must have finished. Each
// shutdown trigger (signal, CLI stopService, CLI failure) sets it a margin
// before its own watchdog fires. The EARLIEST deadline wins: a later trigger
// (a SIGTERM during a stopService) must not move the deadline past a watchdog
// that is already running, or that watchdog could exit mid-close.
func SetDeadline(t time.Time) {
	deadlineMu.Lock()
	if deadline.IsZero() || t.Before(deadline) {
		deadline = t
	}
	deadlineMu.Unlock()
}

// effectiveBudget is budget, shortened to the time left before the deadline
// set with SetDeadline.
func effectiveBudget(budget time.Duration) time.Duration {
	deadlineMu.Lock()
	d := deadline
	deadlineMu.Unlock()
	if d.IsZero() {
		return budget
	}
	if left := time.Until(d); left < budget {
		return left
	}
	return budget
}

type closer struct {
	name    string
	timeout time.Duration
	fn      func() error
	once    sync.Once
	// ok is this closer's outcome, written inside once. sync.Once makes every
	// caller of Do wait for the first to finish, so a second RunClosers caller
	// reads the real outcome instead of assuming success.
	ok bool
}

var (
	closersMu    sync.Mutex
	closers      []*closer
	earlyClosers []*closer
)

// earlyClosersBudget bounds the early phase, which runs BEFORE GRO's
// shutdown: the libp2p host and the RPC servers (graceful HTTP shutdown). It
// is part of the 25s sequence: early 5s + ~0.4s + GRO 10s leaves the regular
// closers ~7.6s before the deadline main sets at 23s. Usually each early
// closer finishes in milliseconds.
const earlyClosersBudget = 5 * time.Second

// RegisterEarly adds a closer that runs in the early phase, before GRO's
// shutdown, newest first. For the producers of work (the libp2p host): closing
// them first stops new blocks and votes arriving while the rest of the node
// winds down.
func RegisterEarly(name string, timeout time.Duration, fn func() error) {
	if fn == nil {
		return
	}
	if timeout <= 0 {
		timeout = DefaultCloserTimeout
	}
	closersMu.Lock()
	earlyClosers = append(earlyClosers, &closer{name: name, timeout: timeout, fn: fn})
	closersMu.Unlock()
}

// RegisterBestEffort adds an action run at the start of every shutdown, on
// its own goroutine, without waiting for it: it uses no closer budget and its
// outcome never affects the shutdown's result or exit code. For things whose
// stop does not matter to the node's state, such as a debug endpoint (the
// profiler): it must not be able to fail or slow the stop. A nil fn is
// ignored.
func RegisterBestEffort(name string, fn func()) {
	if fn == nil {
		return
	}
	closersMu.Lock()
	bestEffort = append(bestEffort, bestEffortAction{name: name, fn: fn})
	closersMu.Unlock()
}

type bestEffortAction struct {
	name string
	fn   func()
}

var bestEffort []bestEffortAction

// runBestEffort starts every best-effort action on its own goroutine and
// returns at once. A panic in one is recovered and reported, never counted.
func runBestEffort() {
	closersMu.Lock()
	list := append([]bestEffortAction(nil), bestEffort...)
	closersMu.Unlock()
	for _, a := range list {
		go func(a bestEffortAction) {
			defer func() {
				if r := recover(); r != nil {
					notice("shutdown: best-effort %q panicked: %v\n", a.name, r)
				}
			}()
			a.fn()
		}(a)
	}
}

// RunEarlyClosers runs the early phase (see RegisterEarly) and reports
// whether every early closer finished cleanly in time.
func RunEarlyClosers() bool {
	return runList(snapshot(&earlyClosers), earlyClosersBudget)
}

func snapshot(list *[]*closer) []*closer {
	closersMu.Lock()
	defer closersMu.Unlock()
	out := make([]*closer, len(*list))
	copy(out, *list)
	return out
}

// Register adds a resource to release at shutdown. timeout bounds this one
// closer (DefaultCloserTimeout if <= 0); a closer that does not return in time
// is abandoned so one stuck resource cannot block exit. A nil fn is ignored.
func Register(name string, timeout time.Duration, fn func() error) {
	if fn == nil {
		return
	}
	if timeout <= 0 {
		timeout = DefaultCloserTimeout
	}
	closersMu.Lock()
	closers = append(closers, &closer{name: name, timeout: timeout, fn: fn})
	closersMu.Unlock()
}

// RegisterFunc is Register for a close function that returns no error.
func RegisterFunc(name string, timeout time.Duration, fn func()) {
	if fn == nil {
		return
	}
	Register(name, timeout, func() error { fn(); return nil })
}

// RunClosers releases every registered resource, newest first, and reports
// whether all of them closed cleanly in time. Safe to call more than once:
// each closer runs at most once.
func RunClosers() bool {
	return runClosers(closersBudget)
}

func runClosers(budget time.Duration) bool {
	return runList(snapshot(&closers), budget)
}

// runList runs list newest first within budget (capped by SetDeadline) and
// reports whether every closer in it finished cleanly. Each closer runs once
// per process; a caller that finds it already run gets its recorded outcome.
func runList(list []*closer, budget time.Duration) bool {
	end := time.Now().Add(effectiveBudget(budget))
	ok := true
	for i := len(list) - 1; i >= 0; i-- {
		c := list[i]
		c.once.Do(func() {
			wait := c.timeout
			if left := time.Until(end); left < wait {
				wait = left
			}
			if wait <= 0 {
				notice("shutdown: closer %q skipped: shutdown budget used up\n", c.name)
				return
			}
			c.ok = runOne(c, wait)
		})
		if !c.ok {
			ok = false
		}
	}
	return ok
}

// runOne runs a single closer with a time limit. On timeout the closer's
// goroutine is left running; the process is about to exit anyway.
func runOne(c *closer, wait time.Duration) bool {
	done := make(chan error, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				done <- fmt.Errorf("panic: %v", r)
			}
		}()
		done <- c.fn()
	}()
	start := time.Now()
	select {
	case err := <-done:
		if err != nil {
			notice("shutdown: closer %q failed after %s: %v\n", c.name, time.Since(start).Round(time.Millisecond), err)
			return false
		}
		notice("shutdown: closer %q closed in %s\n", c.name, time.Since(start).Round(time.Millisecond))
		return true
	case <-time.After(wait):
		notice("shutdown: closer %q did not finish within %s; abandoning it\n", c.name, wait)
		return false
	}
}

// notice writes a shutdown diagnostic to stderr. These lines are printed while
// the telemetry logger is being shut down (it is closed at the end of this
// same sequence, and may already be gone when a second signal arrives), so
// they cannot go through it.
func notice(format string, args ...any) {
	_, _ = fmt.Fprintf(os.Stderr, format, args...) //nolint:forbidigo // stderr: shutdown diagnostics written while the telemetry logger is being torn down
}
