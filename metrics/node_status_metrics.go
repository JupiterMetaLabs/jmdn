package metrics

// Node-status metrics: the node's state as a scraper sees it without asking the
// node anything. Every value here is held in memory and updated where the state
// changes (once per block, or on a halt transition), so a scrape reads a few
// atomics and takes no lock on the block-apply path, makes no database query
// and no RPC call. docs/metrics.md lists them.

import (
	"runtime"
	"sync"
	"sync/atomic"

	"gossipnode/config/version"

	"github.com/prometheus/client_golang/prometheus"
)

// blockHeight is this node's committed tip in this process: the highest block
// it has applied, or the latest_block marker, whichever is higher (see
// NoteBlockHeight). Read lock-free at scrape time.
var blockHeight atomic.Uint64

// BlockHeightGauge reports blockHeight. A GaugeFunc, so concurrent applies
// (blocks with different hashes apply in parallel) cannot leave a lower value
// behind by setting the gauge out of order: the atomic only ever rises.
//
// It follows the latest_block marker as well as the applies because the marker
// is the tip consensus builds on (a live block is admitted at marker+1), and
// it is the only signal for blocks committed without a live apply in this
// process (tip repair, the boot seed). Every marker writer in this build
// advances it only after the block's apply+store succeeded; the one writer
// that stores without applying (the retired FastSync DataSync writer,
// DB_OPs/Nodeinfo/thebe_data_writer.go) has no caller. docs/metrics.md.
var BlockHeightGauge = factory.NewGaugeFunc(prometheus.GaugeOpts{
	Name: "jmdn_block_height",
	Help: "Committed tip of this node: the highest block it has applied, or the latest_block committed-tip marker, whichever is higher; seeded from the stored tip at boot",
}, func() float64 { return float64(blockHeight.Load()) })

// NoteBlockHeight raises jmdn_block_height to n if n is higher. Safe to call
// from any goroutine; costs one atomic load (plus a CAS when it rises).
func NoteBlockHeight(n uint64) {
	for {
		cur := blockHeight.Load()
		if n <= cur || blockHeight.CompareAndSwap(cur, n) {
			return
		}
	}
}

// BlockHeight returns the value jmdn_block_height reports: this node's committed
// tip, seeded from the stored tip at boot; 0 while unknown. One atomic load, no
// database read. The RPC uses it to tell a request above the tip (DEBUG) from a
// missing block (ERROR), so the boot seed (nodeboot.SeedNodeStatusMetrics) must
// run before the RPC servers start.
func BlockHeight() uint64 { return blockHeight.Load() }

// BlockApplyPhaseTotal is the jmdn_block_apply_duration_seconds phase label
// for a whole apply, beside the per-phase labels BlockProcessing defines.
const BlockApplyPhaseTotal = "total"

// blockApplyDurationBuckets cover a fast phase (well under 1 ms lands in the
// first bucket) up to the slowest applies seen (16-90 s before the #336 fix,
// 20-30 s after it), with the resolution where those cluster. 18 buckets.
var blockApplyDurationBuckets = []float64{
	0.001, 0.005, 0.01, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5,
	10, 15, 20, 30, 45, 60, 90, 120,
}

// BlockApplyDurationSeconds times successful block applies, per phase and in
// total, observed once per applied block. The phase label takes only the fixed
// names BlockProcessing defines (its applyPhaseNames) plus "total"; it
// pre-creates those series at init, so no other value is ever used.
var BlockApplyDurationSeconds = factory.NewHistogramVec(
	prometheus.HistogramOpts{
		Name:    "jmdn_block_apply_duration_seconds",
		Help:    "Wall time of successful block applies, per apply phase and in total (phase=\"total\")",
		Buckets: blockApplyDurationBuckets,
	},
	[]string{"phase"},
)

// BlockApplyHaltedGauge is 1 while block apply is halted on this node (the
// block-apply halt, docs/block-apply-halt.md), 0 otherwise. Set by
// BlockProcessing on every halt transition, under the halt's own mutex.
var BlockApplyHaltedGauge = factory.NewGauge(prometheus.GaugeOpts{
	Name: "jmdn_block_apply_halted",
	Help: "1 while block apply is halted on this node (it holds a partially applied block and must be rebuilt), 0 otherwise; read it with jmdn_block_apply_halt_known",
})

// BlockApplyHaltKnownGauge is 1 while jmdn_block_apply_halted is the node's
// real halt state, 0 while that state is unknown: before the halt record is
// first read in this process, and after a read of it failed while the node is
// not halted in this process (block apply then fails closed, refusing every
// block, while jmdn_block_apply_halted reads 0).
// Set by BlockProcessing beside BlockApplyHaltedGauge, under the halt's mutex.
var BlockApplyHaltKnownGauge = factory.NewGauge(prometheus.GaugeOpts{
	Name: "jmdn_block_apply_halt_known",
	Help: "1 when jmdn_block_apply_halted is the node's known halt state; 0 before the halt record is first read, or after a read of it failed while not halted (block apply then refuses every block)",
})

// StartupDBLockFailuresGauge is the number of ThebeDB startup attempts in a
// row that failed on a table lock in this process (the startup schema
// migration timed out or deadlocked on a lock another session holds, or found
// an index build running): 0 when none, back to 0 once ThebeDB opens. Set by
// DB_OPs.RetryOnStartupLockConflict, which retries without a cap; from 5 on,
// jmdn logs each retry at ERROR. The metrics server starts before this step
// (main.go), so a node stuck there is visible to a scraper.
var StartupDBLockFailuresGauge = factory.NewGauge(prometheus.GaugeOpts{
	Name: "jmdn_startup_db_lock_failures",
	Help: "ThebeDB startup attempts in a row that failed on a table lock in this process (jmdn retries without a cap); 0 when none or once ThebeDB opens. 5 or more means startup is stuck behind another session's lock",
})

// SetStartupDBLockFailures sets jmdn_startup_db_lock_failures to n.
func SetStartupDBLockFailures(n int) { StartupDBLockFailuresGauge.Set(float64(n)) }

// BuildInfoGauge is always 1; its labels identify the running binary.
var BuildInfoGauge = factory.NewGauge(prometheus.GaugeOpts{
	Name:        "jmdn_build_info",
	Help:        "Always 1; labels identify the running jmdn build (as jmdn --version prints it)",
	ConstLabels: buildInfoLabels(),
})

func init() {
	BuildInfoGauge.Set(1)
}

// buildInfoLabels are the jmdn_build_info labels: one value per binary.
func buildInfoLabels() prometheus.Labels {
	vi := version.GetVersionInfo()
	commit := vi.GitCommit
	if commit == "" {
		commit = "unknown"
	}
	return prometheus.Labels{
		"version":    version.Tag(),
		"commit":     commit,
		"go_version": runtime.Version(),
	}
}

var registerNodeIsSequencerOnce sync.Once

// RegisterNodeIsSequencer registers jmdn_node_is_sequencer, read from
// isSequencer at scrape time. isSequencer must be cheap and non-blocking
// (main passes seednode.IsSequencer: an uncontended read lock). Registers
// once per process; later calls are no-ops (tests register one func that
// reads a test switch, so their order does not matter).
func RegisterNodeIsSequencer(isSequencer func() bool) {
	registerNodeIsSequencerOnce.Do(func() {
		factory.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "jmdn_node_is_sequencer",
			Help: "1 if this node holds the registered sequencer sign key (registered when this node starts consensus for a block it produces; docs/metrics.md), 0 otherwise",
		}, func() float64 {
			if isSequencer() {
				return 1
			}
			return 0
		})
	})
}
