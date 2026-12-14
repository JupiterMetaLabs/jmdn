package metrics

import (
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"gossipnode/config/version"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func resetBlockHeightForTest(t *testing.T) {
	t.Helper()
	prev := blockHeight.Load()
	blockHeight.Store(0)
	t.Cleanup(func() { blockHeight.Store(prev) })
}

// jmdn_block_height only rises: a lower or equal height leaves it.
func TestNoteBlockHeight_Monotonic(t *testing.T) {
	resetBlockHeightForTest(t)
	if got := testutil.ToFloat64(BlockHeightGauge); got != 0 {
		t.Fatalf("initial height %v, want 0", got)
	}
	for _, step := range []struct{ note, want uint64 }{
		{10, 10}, {12, 12}, {11, 12}, {12, 12}, {0, 12}, {13, 13},
	} {
		NoteBlockHeight(step.note)
		if got := testutil.ToFloat64(BlockHeightGauge); got != float64(step.want) {
			t.Fatalf("after NoteBlockHeight(%d): %v, want %d", step.note, got, step.want)
		}
	}
}

// Concurrent applies of different heights leave the highest (run with -race).
func TestNoteBlockHeight_ConcurrentLeavesMax(t *testing.T) {
	resetBlockHeightForTest(t)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := uint64(0); i < 1000; i++ {
				NoteBlockHeight(i*8 + uint64(g))
			}
		}(g)
	}
	wg.Wait()
	if got := testutil.ToFloat64(BlockHeightGauge); got != 7999 {
		t.Fatalf("height %v, want 7999", got)
	}
}

func TestBlockApplyHaltGauges_Transitions(t *testing.T) {
	t.Cleanup(func() { BlockApplyHaltedGauge.Set(0); BlockApplyHaltKnownGauge.Set(0) })
	for name, g := range map[string]prometheus.Gauge{
		"jmdn_block_apply_halted":     BlockApplyHaltedGauge,
		"jmdn_block_apply_halt_known": BlockApplyHaltKnownGauge,
	} {
		for _, v := range []float64{0, 1, 1, 0} {
			g.Set(v)
			if got := testutil.ToFloat64(g); got != v {
				t.Fatalf("%s %v, want %v", name, got, v)
			}
		}
	}
}

// jmdn_build_info is 1 with exactly version, commit and go_version.
func TestBuildInfo_Labels(t *testing.T) {
	want := `
# HELP jmdn_build_info Always 1; labels identify the running jmdn build (as jmdn --version prints it)
# TYPE jmdn_build_info gauge
jmdn_build_info{commit="` + commitOrUnknown() + `",go_version="` + runtime.Version() + `",version="` + version.Tag() + `"} 1
`
	if err := testutil.GatherAndCompare(DefaultRegistry, strings.NewReader(want), "jmdn_build_info"); err != nil {
		t.Fatal(err)
	}
}

func commitOrUnknown() string {
	if c := version.GetVersionInfo().GitCommit; c != "" {
		return c
	}
	return "unknown"
}

func TestBlockApplyDurationBuckets(t *testing.T) {
	b := blockApplyDurationBuckets
	if b[0] > 0.001 || b[len(b)-1] < 120 {
		t.Fatalf("buckets %v do not span 1ms..120s", b)
	}
	for i := 1; i < len(b); i++ {
		if b[i] <= b[i-1] {
			t.Fatalf("buckets not increasing at %d: %v", i, b)
		}
	}
}

// testIsSequencer is what jmdn_node_is_sequencer reads in this test binary.
// RegisterNodeIsSequencer keeps the first func registered in a process, so
// every test registers the same func (testIsSequencer.Load) and sets the
// switch: whichever test registers first, under -shuffle or -count=2, the
// registered func is that one.
var testIsSequencer atomic.Bool

// useTestIsSequencer registers testIsSequencer and sets it to v for the test.
func useTestIsSequencer(t *testing.T, v bool) {
	t.Helper()
	RegisterNodeIsSequencer(testIsSequencer.Load)
	prev := testIsSequencer.Swap(v)
	t.Cleanup(func() { testIsSequencer.Store(prev) })
}

// jmdn_node_is_sequencer follows the function it was registered with, read
// at scrape time; a second registration is a no-op (no duplicate panic).
func TestRegisterNodeIsSequencer(t *testing.T) {
	useTestIsSequencer(t, false)
	RegisterNodeIsSequencer(func() bool { return true }) // ignored
	expect := func(v string) {
		t.Helper()
		want := `
# HELP jmdn_node_is_sequencer 1 if this node holds the registered sequencer sign key (registered when this node starts consensus for a block it produces; docs/metrics.md), 0 otherwise
# TYPE jmdn_node_is_sequencer gauge
jmdn_node_is_sequencer ` + v + `
`
		if err := testutil.GatherAndCompare(DefaultRegistry, strings.NewReader(want), "jmdn_node_is_sequencer"); err != nil {
			t.Fatal(err)
		}
	}
	expect("0")
	testIsSequencer.Store(true)
	expect("1")
}

// The /metrics handler jmdn serves exposes every node-status metric, with the
// Go and process collectors beside them. Logs the jmdn_* lines (go test -v).
func TestNodeStatusMetrics_ServedOnMetricsEndpoint(t *testing.T) {
	resetBlockHeightForTest(t)
	NoteBlockHeight(123456)
	useTestIsSequencer(t, false)
	BlockApplyDurationSeconds.WithLabelValues(BlockApplyPhaseTotal).Observe(21.5)

	srv := httptest.NewServer(promhttp.HandlerFor(DefaultRegistry, promhttp.HandlerOpts{}))
	defer srv.Close()
	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	text := string(body)
	for _, name := range []string{
		"jmdn_block_height 123456",
		`jmdn_block_apply_duration_seconds_bucket{phase="total",le="30"}`,
		"jmdn_block_apply_halted ",
		"jmdn_block_apply_halt_known ",
		"jmdn_build_info{",
		"jmdn_node_is_sequencer ",
		"jmdn_startup_db_lock_failures 0",
		"process_start_time_seconds ",
		"go_goroutines ",
	} {
		if !strings.Contains(text, name) {
			t.Errorf("/metrics lacks %q", name)
		}
	}
	var sample []string
	for _, l := range strings.Split(text, "\n") {
		if strings.HasPrefix(l, "jmdn_block_") || strings.HasPrefix(l, "jmdn_build_info") ||
			strings.HasPrefix(l, "jmdn_node_is_sequencer") || strings.HasPrefix(l, "jmdn_startup_db_lock_failures") ||
			strings.HasPrefix(l, "process_start_time_seconds") {
			sample = append(sample, l)
		}
	}
	t.Logf("sample /metrics (node-status lines):\n%s", strings.Join(sample, "\n"))
}
