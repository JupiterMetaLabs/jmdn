package DB_OPs

import (
	"testing"

	"gossipnode/metrics"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

// LatestBlockMarker reads the stored marker only: unset is 0, garbage is an
// error, and it writes nothing.
func TestLatestBlockMarker(t *testing.T) {
	h := newTipChainHandle()
	SetGlobalHandle(h)
	t.Cleanup(func() { SetGlobalHandle(nil) })

	if v, err := LatestBlockMarker(); err != nil || v != 0 {
		t.Fatalf("unset marker: %d, %v; want 0, nil", v, err)
	}
	h.kv[LatestBlockMarkerKey] = []byte("4242")
	if v, err := LatestBlockMarker(); err != nil || v != 4242 {
		t.Fatalf("marker: %d, %v; want 4242, nil", v, err)
	}
	h.kv[LatestBlockMarkerKey] = []byte("not-a-number")
	if _, err := LatestBlockMarker(); err == nil {
		t.Fatal("garbage marker: want an error")
	}
	if len(h.kv) != 1 {
		t.Fatalf("LatestBlockMarker wrote to the KV: %v", h.kv)
	}
}

// The committed-tip marker advancing raises jmdn_block_height (tip repair
// reaches the metric through it).
func TestUpdateLatestBlockMonotonic_RaisesBlockHeight(t *testing.T) {
	h := newTipChainHandle()
	SetGlobalHandle(h)
	t.Cleanup(func() { SetGlobalHandle(nil) })

	// Above anything noted so far: the gauge is process-wide and only rises,
	// so a fixed height would fail under -count=2 or -shuffle.
	height := uint64(testutil.ToFloat64(metrics.BlockHeightGauge)) + 1<<20
	if _, moved, err := UpdateLatestBlockMonotonic(height); err != nil || !moved {
		t.Fatalf("advance: moved=%v err=%v", moved, err)
	}
	if got := testutil.ToFloat64(metrics.BlockHeightGauge); got != float64(height) {
		t.Fatalf("jmdn_block_height %v, want %d", got, height)
	}
	if _, moved, _ := UpdateLatestBlockMonotonic(height - 5); moved {
		t.Fatal("marker moved backwards")
	}
	if got := testutil.ToFloat64(metrics.BlockHeightGauge); got != float64(height) {
		t.Fatalf("jmdn_block_height %v after a lower update, want %d", got, height)
	}
}
