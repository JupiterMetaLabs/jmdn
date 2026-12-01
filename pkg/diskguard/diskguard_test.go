package diskguard

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"gossipnode/config/settings"
)

type alertRec struct {
	low  bool
	path string
}

// harness: free space per measured path, a controllable clock, recorded
// alerts, and fresh guard state.
type harness struct {
	mu     sync.Mutex
	free   map[string]uint64 // checked path -> MiB free
	errs   map[string]error
	calls  int
	now    time.Time
	alerts []alertRec
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	h := &harness{free: map[string]uint64{}, errs: map[string]error{}, now: time.Unix(1_700_000_000, 0)}
	prevFree, prevNow, prevAlert := freeBytesFn, nowFn, sendAlertFn
	freeBytesFn = func(p string) (uint64, error) {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.calls++
		if err := h.errs[p]; err != nil {
			return 0, err
		}
		mb, ok := h.free[p]
		if !ok {
			mb = 1 << 20 // plenty unless a test says otherwise
		}
		return mb << 20, nil
	}
	nowFn = func() time.Time { return h.now }
	sendAlertFn = func(_ context.Context, low bool, v *Volume, _ uint64) {
		r := alertRec{low: low}
		if v != nil {
			r.path = v.Path
		}
		h.alerts = append(h.alerts, r)
	}
	resetState()
	t.Cleanup(func() {
		freeBytesFn, nowFn, sendAlertFn = prevFree, prevNow, prevAlert
		resetState()
	})
	return h
}

func resetState() {
	state.mu.Lock()
	state.low, state.lastLog, state.lastAlert, state.warnedPaths = false, time.Time{}, time.Time{}, nil
	state.mu.Unlock()
}

func cfgWith(minMB uint64, kv string, watch ...string) *settings.NodeConfig {
	c := settings.DefaultConfig()
	c.Storage.MinFreeMB = minMB
	c.Thebe.KVPath = kv
	c.Thebe.CDC.Enabled = false
	c.Storage.WatchPaths = watch
	return &c
}

func TestCheck_DisabledReadsNothing(t *testing.T) {
	h := newHarness(t)
	if err := checkWith(cfgWith(0, t.TempDir())); err != nil {
		t.Fatalf("disabled guard: %v", err)
	}
	if h.calls != 0 {
		t.Fatalf("disabled guard measured %d volumes", h.calls)
	}
}

// Below the threshold: ErrLow naming the volume, one alert; while it stays
// low the alert repeats only after the re-alert interval; recovery clears it
// and alerts once.
func TestCheck_LowThenRecovered(t *testing.T) {
	h := newHarness(t)
	kv, pg := t.TempDir(), t.TempDir()
	cfg := cfgWith(2048, kv, pg)
	h.free[pg] = 1500

	err := checkWith(cfg)
	if !errors.Is(err, ErrLow) || !strings.Contains(err.Error(), pg) || !strings.Contains(err.Error(), "1500 MiB free") {
		t.Fatalf("want ErrLow naming %s with 1500 MiB, got %v", pg, err)
	}
	h.now = h.now.Add(5 * time.Minute)
	if err := checkWith(cfg); !errors.Is(err, ErrLow) {
		t.Fatalf("still low: %v", err)
	}
	if len(h.alerts) != 1 || !h.alerts[0].low || h.alerts[0].path != pg {
		t.Fatalf("alerts after 5 min = %+v, want one low alert for %s", h.alerts, pg)
	}
	h.now = h.now.Add(realertEvery)
	_ = checkWith(cfg)
	if len(h.alerts) != 2 {
		t.Fatalf("alerts after the re-alert interval = %d, want 2", len(h.alerts))
	}

	h.free[pg] = 4096
	if err := checkWith(cfg); err != nil {
		t.Fatalf("recovered: %v", err)
	}
	if len(h.alerts) != 3 || h.alerts[2].low {
		t.Fatalf("want a recovery alert, got %+v", h.alerts)
	}
	if err := checkWith(cfg); err != nil || len(h.alerts) != 3 {
		t.Fatalf("steady healthy state must not re-alert: err=%v alerts=%d", err, len(h.alerts))
	}
}

// Exactly at the threshold is enough.
func TestCheck_AtThresholdPasses(t *testing.T) {
	h := newHarness(t)
	kv := t.TempDir()
	h.free[kv] = 2048
	if err := checkWith(cfgWith(2048, kv)); err != nil {
		t.Fatalf("at threshold: %v", err)
	}
}

// A volume that cannot be read is skipped, not a reason to refuse every block.
func TestCheck_UnreadableVolumeSkipped(t *testing.T) {
	h := newHarness(t)
	kv, bad := t.TempDir(), t.TempDir()
	h.errs[bad] = errors.New("permission denied")
	if err := checkWith(cfgWith(2048, kv, bad)); err != nil {
		t.Fatalf("unreadable volume must be skipped: %v", err)
	}
}

// A path that does not exist yet is measured at its nearest existing ancestor.
func TestMeasure_MissingPathUsesAncestor(t *testing.T) {
	newHarness(t)
	root := t.TempDir()
	missing := filepath.Join(root, "not", "yet", "kv")
	v := Measure([]string{missing})
	if len(v) != 1 || v[0].Err != nil || v[0].Checked != root {
		t.Fatalf("got %+v, want measured at %s", v, root)
	}
}

// Watched: kv_path always, the CDC paths only with CDC enabled, then
// watch_paths; never the floor file; duplicates and blanks dropped.
func TestWatchedPaths_DefaultsAndDedupe(t *testing.T) {
	c := settings.DefaultConfig()
	c.Thebe.KVPath = "/opt/jmdn/DB"
	c.Thebe.CDC.LogPath = "/opt/jmdn/data/eventlog.duckdb"
	c.Thebe.CDC.DLQPath = ""
	c.Checkpoint.FloorFile = "/opt/jmdn/checkpoint-floor.json"
	c.Storage.WatchPaths = []string{" /var/lib/postgresql ", "/opt/jmdn/DB", ""}

	c.Thebe.CDC.Enabled = false
	if got, want := strings.Join(WatchedPaths(&c), ","), "/opt/jmdn/DB,/var/lib/postgresql"; got != want {
		t.Fatalf("CDC off: got %s\nwant %s", got, want)
	}
	c.Thebe.CDC.Enabled = true
	if got, want := strings.Join(WatchedPaths(&c), ","), "/opt/jmdn/DB,/opt/jmdn/data/eventlog.duckdb,/var/lib/postgresql"; got != want {
		t.Fatalf("CDC on: got %s\nwant %s", got, want)
	}
}

func TestBypass(t *testing.T) {
	if Bypassed(context.Background()) {
		t.Fatal("plain context bypassed")
	}
	if !Bypassed(WithBypass(context.Background())) {
		t.Fatal("WithBypass not seen")
	}
}

// The real statfs reads a real, positive number for the temp directory.
func TestFreeBytes_Real(t *testing.T) {
	b, err := freeBytes(os.TempDir())
	if err != nil || b == 0 {
		t.Fatalf("freeBytes(%s) = %d, %v", os.TempDir(), b, err)
	}
}

func TestDescribe(t *testing.T) {
	newHarness(t)
	if got := Describe(cfgWith(0, t.TempDir())); !strings.Contains(got, "disabled") {
		t.Fatalf("disabled: %q", got)
	}
	kv := t.TempDir()
	if got := Describe(cfgWith(2048, kv)); !strings.Contains(got, "threshold 2048 MiB") || !strings.Contains(got, kv) {
		t.Fatalf("enabled: %q", got)
	}
}
