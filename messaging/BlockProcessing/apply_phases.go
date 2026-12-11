package BlockProcessing

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/JupiterMetaLabs/ion"

	"gossipnode/DB_OPs"
	"gossipnode/config"
	"gossipnode/metrics"

	"github.com/prometheus/client_golang/prometheus"
)

// Block-apply phases, in the order processBlockTransactions runs them. Each
// phase is the wall time from the end of the previous one, so the phases add
// up to the apply's total duration (the "Block processed successfully"
// duration field).
const (
	phaseMarkerCheck = iota // block-processed marker read
	phasePrep               // disk guard, ART ordinal floor
	phaseSnapshot           // rollback snapshot of every affected account
	phasePrefilter          // tx_processed marker batch lookup
	phaseTxs                // per-tx apply loop, including group commits it triggers
	phaseGroupCommit        // commit of the last open group
	phaseFingerprint        // post-apply state fingerprint (contract execution on)
	phaseStore              // StoreZKBlock (block, snapshot, proof, tx rows)
	phaseBlockMarker        // block-processed marker and processing-marker cleanup
	numApplyPhases
)

var applyPhaseNames = [numApplyPhases]string{
	"marker_check", "prep", "snapshot", "prefilter", "txs",
	"group_commit", "fingerprint", "store", "block_marker",
}

// The jmdn_block_apply_duration_seconds series, one per phase plus "total",
// resolved once here so an apply observes without a label lookup. Resolving
// them also creates every series at boot, and no other phase value is ever
// used: the label set is exactly applyPhaseNames plus "total".
var (
	applyPhaseObservers [numApplyPhases]prometheus.Observer
	applyTotalObserver  = metrics.BlockApplyDurationSeconds.WithLabelValues(metrics.BlockApplyPhaseTotal)
)

func init() {
	for i, n := range applyPhaseNames {
		applyPhaseObservers[i] = metrics.BlockApplyDurationSeconds.WithLabelValues(n)
	}
}

// applyPhases times one block apply. It reads the clock once per phase, so it
// costs nothing measurable next to the database work it times.
type applyPhases struct {
	entry      time.Time // processBlockTransactions entry, before the apply gate and block lock
	start      time.Time // apply start (startTime), after the block lock
	last       time.Time
	dur        [numApplyPhases]time.Duration
	ran        [numApplyPhases]bool // the phase was marked at least once
	lockWait   time.Duration        // waits for the state-apply lock taken for a group
	fp         DB_OPs.FingerprintStats
	fpComputed bool
}

func newApplyPhases(entry, start time.Time) *applyPhases {
	return &applyPhases{entry: entry, start: start, last: start}
}

// mark ends the current phase: the time since the previous mark is added to
// phase p (a phase reached more than once accumulates).
func (p *applyPhases) mark(phase int) {
	now := time.Now()
	p.dur[phase] += now.Sub(p.last)
	p.ran[phase] = true
	p.last = now
}

// observe records a successful apply in jmdn_block_apply_duration_seconds:
// total, and each phase that ran (a phase that did not run on this block, such
// as fingerprint with contract execution off, is not observed as zero). Once
// per block; no allocation, no lock beyond the histograms' own atomics.
func (p *applyPhases) observe(total time.Duration) {
	applyTotalObserver.Observe(total.Seconds())
	for i, d := range p.dur {
		if p.ran[i] {
			applyPhaseObservers[i].Observe(d.Seconds())
		}
	}
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

// summary renders the non-zero phases as "name=ms ..." in apply order, for a
// reader scanning the journal; the same values are also emitted as numeric
// fields for aggregation.
func (p *applyPhases) summary() string {
	var b strings.Builder
	for i, d := range p.dur {
		if d == 0 {
			continue
		}
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(applyPhaseNames[i])
		b.WriteByte('=')
		b.WriteString(strconv.FormatFloat(ms(d), 'f', 1, 64))
	}
	return b.String()
}

// emit writes the one per-block phase summary (Info) and returns the apply's
// total duration it reported. outcome is "success" or "failed"; the failure
// itself is logged at its own site.
func (p *applyPhases) emit(ctx context.Context, block *config.ZKBlock, outcome string) time.Duration {
	total := time.Since(p.start)
	fields := make([]ion.Field, 0, 26)
	fields = append(fields,
		ion.Int64("block_number", int64(block.BlockNumber)),
		ion.String("block_hash", block.BlockHash.Hex()),
		ion.String("outcome", outcome),
		ion.Int("transaction_count", len(block.Transactions)),
		ion.Float64("duration_ms", ms(total)),
		ion.Float64("entry_wait_ms", ms(p.start.Sub(p.entry))),
		ion.String("phases_ms", p.summary()),
	)
	attributed := time.Duration(0)
	for i, d := range p.dur {
		attributed += d
		fields = append(fields, ion.Float64(applyPhaseNames[i]+"_ms", ms(d)))
	}
	// Time after the last completed phase: the failing phase on a failed
	// apply, the applied-anchor update on a successful one.
	fields = append(fields, ion.Float64("unattributed_ms", ms(total-attributed)))
	fields = append(fields, ion.Float64("state_lock_wait_ms", ms(p.lockWait)))
	if p.fpComputed {
		fields = append(fields,
			ion.Int("fp_accounts", p.fp.Accounts),
			ion.Int("fp_pages", p.fp.Pages),
			ion.Float64("fp_accounts_read_ms", ms(p.fp.AccountsRead)),
			ion.Float64("fp_accounts_fold_ms", ms(p.fp.AccountsFold)),
			ion.Float64("fp_contracts_ms", ms(p.fp.Contracts)),
		)
	}
	fields = append(fields,
		ion.String("topic", TOPIC),
		ion.String("function", "BlockProcessing.ProcessBlockTransactions"),
	)
	logger().Info(ctx, "Block apply phases", fields...)
	return total
}
