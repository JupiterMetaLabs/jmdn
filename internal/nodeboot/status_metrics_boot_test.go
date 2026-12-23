package nodeboot

import (
	"context"
	"errors"
	"testing"

	"gossipnode/metrics"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

func stubStatusBoot(t *testing.T, marker uint64, markerErr error, anchor uint64, anchorOK bool, anchorErr, haltErr error) *int {
	t.Helper()
	prevM, prevA, prevH := statusBootTipMarker, statusBootAppliedTip, statusBootHaltLoadErr
	haltLoads := 0
	statusBootTipMarker = func() (uint64, error) { return marker, markerErr }
	statusBootAppliedTip = func() (uint64, bool, error) { return anchor, anchorOK, anchorErr }
	statusBootHaltLoadErr = func() error { haltLoads++; return haltErr }
	t.Cleanup(func() { statusBootTipMarker, statusBootAppliedTip, statusBootHaltLoadErr = prevM, prevA, prevH })
	return &haltLoads
}

func blockHeightMetric() float64 { return testutil.ToFloat64(metrics.BlockHeightGauge) }

// freshHeightBase returns a height above anything jmdn_block_height holds.
// The gauge is process-wide and only rises, so each test takes its heights
// from here rather than fixed values (-count=2 and -shuffle reorder them).
func freshHeightBase() uint64 { return uint64(blockHeightMetric()) + 1<<20 }

// The boot seed takes the higher of the marker and the applied anchor, and
// loads the halt record once.
func TestSeedNodeStatusMetrics(t *testing.T) {
	base := freshHeightBase()
	loads := stubStatusBoot(t, base+3, nil, base+7, true, nil, nil)
	if err := SeedNodeStatusMetrics(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := blockHeightMetric(); got != float64(base+7) {
		t.Fatalf("height %v, want the anchor %d", got, base+7)
	}
	if *loads != 1 {
		t.Fatalf("halt loaded %d times, want 1", *loads)
	}

	stubStatusBoot(t, base+20, nil, base+9, true, nil, nil)
	if err := SeedNodeStatusMetrics(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := blockHeightMetric(); got != float64(base+20) {
		t.Fatalf("height %v, want the marker %d", got, base+20)
	}
}

// A failed read is returned (and logged); the reads that worked still count.
func TestSeedNodeStatusMetrics_Errors(t *testing.T) {
	base := freshHeightBase()
	loads := stubStatusBoot(t, 0, errors.New("kv down"), base, true, nil, errors.New("halt record unreadable"))
	if err := SeedNodeStatusMetrics(context.Background()); err == nil {
		t.Fatal("want the read errors")
	}
	if got := blockHeightMetric(); got != float64(base) {
		t.Fatalf("height %v, want the anchor %d", got, base)
	}
	if *loads != 1 {
		t.Fatalf("halt loaded %d times, want 1", *loads)
	}
}
