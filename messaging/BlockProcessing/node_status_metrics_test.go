package BlockProcessing

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"testing"
	"time"

	"gossipnode/DB_OPs"
	"gossipnode/config"
	"gossipnode/metrics"
	"gossipnode/pkg/diskguard"

	"github.com/ethereum/go-ethereum/common"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
)

// histCount returns an observer's sample count.
func histCount(t *testing.T, o prometheus.Observer) uint64 {
	t.Helper()
	m, ok := o.(prometheus.Metric)
	if !ok {
		t.Fatalf("observer %T is not a metric", o)
	}
	var pb dto.Metric
	if err := m.Write(&pb); err != nil {
		t.Fatal(err)
	}
	return pb.GetHistogram().GetSampleCount()
}

// phaseCounts snapshots every phase's and total's sample count.
func phaseCounts(t *testing.T) (phases [numApplyPhases]uint64, total uint64) {
	t.Helper()
	for i := range applyPhaseObservers {
		phases[i] = histCount(t, applyPhaseObservers[i])
	}
	return phases, histCount(t, applyTotalObserver)
}

// The histogram's phase label takes exactly the defined phases plus "total".
func TestApplyDurationHistogram_LabelSetIsTheDefinedPhases(t *testing.T) {
	fams, err := metrics.DefaultRegistry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, f := range fams {
		if f.GetName() != "jmdn_block_apply_duration_seconds" {
			continue
		}
		if f.GetType() != dto.MetricType_HISTOGRAM {
			t.Fatalf("type %v, want histogram", f.GetType())
		}
		for _, m := range f.GetMetric() {
			if len(m.GetLabel()) != 1 || m.GetLabel()[0].GetName() != "phase" {
				t.Fatalf("labels %v, want only phase", m.GetLabel())
			}
			got = append(got, m.GetLabel()[0].GetValue())
		}
	}
	want := append(append([]string{}, applyPhaseNames[:]...), metrics.BlockApplyPhaseTotal)
	sort.Strings(got)
	sort.Strings(want)
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("phase label values %v, want %v", got, want)
	}
}

// observe records total and each phase that ran, and not a phase that did not.
func TestApplyPhasesObserve_OnlyPhasesThatRan(t *testing.T) {
	beforePhases, beforeTotal := phaseCounts(t)
	p := newApplyPhases(time.Now(), time.Now())
	p.mark(phaseMarkerCheck)
	p.mark(phaseTxs)
	p.mark(phaseTxs) // twice: still one observation
	p.observe(1500 * time.Millisecond)

	afterPhases, afterTotal := phaseCounts(t)
	if afterTotal != beforeTotal+1 {
		t.Fatalf("total count %d -> %d, want +1", beforeTotal, afterTotal)
	}
	for i := range afterPhases {
		want := beforePhases[i]
		if i == phaseMarkerCheck || i == phaseTxs {
			want++
		}
		if afterPhases[i] != want {
			t.Fatalf("phase %s count %d, want %d", applyPhaseNames[i], afterPhases[i], want)
		}
	}
}

// A successful apply raises jmdn_block_height and observes the histogram once;
// a refused one does neither.
func TestProcessBlock_StatusMetrics(t *testing.T) {
	resetApplyHaltForTest(t)
	m := withMemAccounts(t, nil)
	prev := diskCheck
	diskCheck = func() error { return nil }
	t.Cleanup(func() { diskCheck = prev })

	coinbase, zkvm := acctA, acctZ
	// Above anything noted so far: the gauge is process-wide and only rises,
	// so a fixed height would fail under -count=2 or -shuffle.
	height := uint64(testutil.ToFloat64(metrics.BlockHeightGauge)) + 1<<20
	blk := &config.ZKBlock{BlockNumber: height, BlockHash: common.HexToHash("0x5a7e"), CoinbaseAddr: &coinbase, ZKVMAddr: &zkvm}

	beforePhases, beforeTotal := phaseCounts(t)
	if err := ProcessBlockTransactions(context.Background(), blk, nil); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if got := testutil.ToFloat64(metrics.BlockHeightGauge); got != float64(height) {
		t.Fatalf("jmdn_block_height %v, want %d", got, height)
	}
	afterPhases, afterTotal := phaseCounts(t)
	if afterTotal != beforeTotal+1 {
		t.Fatalf("total count %d -> %d, want +1", beforeTotal, afterTotal)
	}
	for _, ph := range []int{phaseMarkerCheck, phasePrep, phaseSnapshot, phasePrefilter, phaseTxs, phaseGroupCommit, phaseBlockMarker} {
		if afterPhases[ph] != beforePhases[ph]+1 {
			t.Fatalf("phase %s count %d -> %d, want +1", applyPhaseNames[ph], beforePhases[ph], afterPhases[ph])
		}
	}
	// No store func and contract execution off: those phases did not run.
	for _, ph := range []int{phaseStore, phaseFingerprint} {
		if afterPhases[ph] != beforePhases[ph] {
			t.Fatalf("phase %s observed though it did not run", applyPhaseNames[ph])
		}
	}

	// A block already applied (its block marker present) is skipped: no
	// observation. (A zero-tx block writes no marker of its own.)
	if err := m.PutSyncKV(DB_OPs.BlockProcessedKey(blk.BlockHash.Hex()), []byte("1")); err != nil {
		t.Fatal(err)
	}
	if err := ProcessBlockTransactions(context.Background(), blk, nil); err != nil {
		t.Fatalf("duplicate: %v", err)
	}
	if _, total := phaseCounts(t); total != afterTotal {
		t.Fatalf("duplicate observed: total %d -> %d", afterTotal, total)
	}

	// A refused apply (low disk) of a higher block: no observation, no height.
	diskCheck = func() error { return fmt.Errorf("%w: test volume", diskguard.ErrLow) }
	refused := &config.ZKBlock{BlockNumber: height + 1, BlockHash: common.HexToHash("0x5a7f"), CoinbaseAddr: &coinbase, ZKVMAddr: &zkvm}
	if err := ProcessBlockTransactions(context.Background(), refused, nil); !errors.Is(err, diskguard.ErrLow) {
		t.Fatalf("want ErrLow, got %v", err)
	}
	if _, total := phaseCounts(t); total != afterTotal {
		t.Fatalf("failed apply observed: total %d -> %d", afterTotal, total)
	}
	if got := testutil.ToFloat64(metrics.BlockHeightGauge); got != float64(height) {
		t.Fatalf("jmdn_block_height %v after a refused apply, want %d", got, height)
	}
}

func haltedGauge() float64    { return testutil.ToFloat64(metrics.BlockApplyHaltedGauge) }
func haltKnownGauge() float64 { return testutil.ToFloat64(metrics.BlockApplyHaltKnownGauge) }

// jmdn_block_apply_halted follows the halt: set on a halt, on loading a halt
// recorded before a restart, and cleared by ClearApplyHalt.
func TestApplyHalt_Gauge(t *testing.T) {
	resetApplyHaltForTest(t)
	if haltedGauge() != 0 {
		t.Fatalf("halted gauge %v before any halt, want 0", haltedGauge())
	}
	haltApply(context.Background(), "block 9 failed")
	if haltedGauge() != 1 {
		t.Fatalf("halted gauge %v after a halt, want 1", haltedGauge())
	}
	HaltApply(context.Background(), "a second reason") // already halted
	if haltedGauge() != 1 {
		t.Fatalf("halted gauge %v after a second halt, want 1", haltedGauge())
	}

	// Restart: the gauge starts at 0, and loading the record sets it.
	simulateRestart()
	if haltedGauge() != 0 {
		t.Fatalf("halted gauge %v on a fresh start, want 0", haltedGauge())
	}
	if got := haltReason(t); got != "block 9 failed" {
		t.Fatalf("loaded reason %q", got)
	}
	if haltedGauge() != 1 {
		t.Fatalf("halted gauge %v after loading the recorded halt, want 1", haltedGauge())
	}

	if _, err := ClearApplyHalt(); err != nil {
		t.Fatal(err)
	}
	if haltedGauge() != 0 {
		t.Fatalf("halted gauge %v after clear, want 0", haltedGauge())
	}
	if haltReason(t) != "" || haltedGauge() != 0 {
		t.Fatalf("after clear and re-read: reason %q gauge %v", haltReason(t), haltedGauge())
	}
}

// A failed clear leaves the halt, and the gauge, in place; an unreadable record
// does not set it.
func TestApplyHalt_GaugeOnErrors(t *testing.T) {
	resetApplyHaltForTest(t)
	haltApply(context.Background(), "block 10 failed")
	prevErase := eraseApplyHalt
	eraseApplyHalt = func() error { return errors.New("kv unavailable") }
	if _, err := ClearApplyHalt(); err == nil {
		t.Fatal("clear succeeded with a failing erase")
	}
	eraseApplyHalt = prevErase
	if haltedGauge() != 1 {
		t.Fatalf("halted gauge %v after a failed clear, want 1", haltedGauge())
	}

	simulateRestart()
	recordedApplyHalt = func() (string, error) { return "", errors.New("kv unavailable") }
	if _, _, err := ApplyHaltStatus(); err == nil {
		t.Fatal("want a read error")
	}
	if haltedGauge() != 0 {
		t.Fatalf("halted gauge %v after an unreadable record, want 0", haltedGauge())
	}
}

// jmdn_block_apply_halt_known tells "not halted" from "halt state unknown":
// 0 at start and while the halt record cannot be read (block apply refuses
// every block then, with jmdn_block_apply_halted at 0), 1 once it is read.
func TestApplyHalt_KnownGauge(t *testing.T) {
	recorded := resetApplyHaltForTest(t)
	if haltKnownGauge() != 0 {
		t.Fatalf("halt_known %v on a fresh start, want 0", haltKnownGauge())
	}

	// The record cannot be read: unknown, and apply fails closed.
	readOK := recordedApplyHalt
	recordedApplyHalt = func() (string, error) { return "", errors.New("kv unavailable") }
	if _, err := ApplyHaltReason(); err == nil {
		t.Fatal("want a read error")
	}
	if haltKnownGauge() != 0 || haltedGauge() != 0 {
		t.Fatalf("unreadable record: halt_known %v halted %v, want 0 0", haltKnownGauge(), haltedGauge())
	}

	// A successful load: known, not halted.
	recordedApplyHalt = readOK
	if haltReason(t) != "" {
		t.Fatal("halted with an empty record")
	}
	if haltKnownGauge() != 1 || haltedGauge() != 0 {
		t.Fatalf("after a load: halt_known %v halted %v, want 1 0", haltKnownGauge(), haltedGauge())
	}

	// Restart with a recorded halt: a successful load gives known and halted.
	*recorded = "block 11 failed"
	simulateRestart()
	if haltReason(t) != "block 11 failed" || haltKnownGauge() != 1 || haltedGauge() != 1 {
		t.Fatalf("after loading a halt: halt_known %v halted %v, want 1 1", haltKnownGauge(), haltedGauge())
	}

	// A clear erases the record: known, not halted. The record is read again
	// on the next check; if that read fails, the state is unknown again.
	if _, err := ClearApplyHalt(); err != nil {
		t.Fatal(err)
	}
	if haltKnownGauge() != 1 || haltedGauge() != 0 {
		t.Fatalf("after clear: halt_known %v halted %v, want 1 0", haltKnownGauge(), haltedGauge())
	}
	recordedApplyHalt = func() (string, error) { return "", errors.New("kv unavailable") }
	if _, err := ApplyHaltReason(); err == nil {
		t.Fatal("want a read error")
	}
	if haltKnownGauge() != 0 {
		t.Fatalf("unreadable record after clear: halt_known %v, want 0", haltKnownGauge())
	}

	// A halt in this process is known even while the record cannot be read.
	haltApply(context.Background(), "block 12 failed")
	if _, err := ApplyHaltReason(); err == nil {
		t.Fatal("want a read error")
	}
	if haltKnownGauge() != 1 || haltedGauge() != 1 {
		t.Fatalf("halted with an unreadable record: halt_known %v halted %v, want 1 1", haltKnownGauge(), haltedGauge())
	}
}
