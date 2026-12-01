// Package diskguard refuses to start a block apply when a data volume is
// nearly full.
//
// WHY (2026-11-30 v3 mainnet incident): four nodes filled their disk. Writes
// then failed part-way through a block. ThebeDB had already committed the SQL
// side when the KV write hit ENOSPC, and the nodes ended with damaged state
// that needed a rebuild. Refusing a block BEFORE it touches state, while there
// is still headroom, turns that into a node that simply falls behind and
// catches up once space is freed.
//
// WHAT IS WATCHED: where block data is written: the volume of thebe.kv_path,
// of thebe.cdc.log_path and thebe.cdc.dlq_path when CDC is enabled, and of
// every storage.watch_paths entry. jmdn cannot see the Postgres data directory from its database role,
// so an operator whose Postgres lives on another volume lists it in
// storage.watch_paths (the boot line names what is watched).
//
// THRESHOLD: storage.min_free_mb (default 2048). 0 disables the guard.
//
// FAILURE OF THE CHECK ITSELF: a path whose volume cannot be read (permission,
// a mount gone) is skipped with a warning rather than refusing every block; the
// guard protects against a full disk, not against a misconfigured path.
package diskguard

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"gossipnode/Sequencer/Alerts"
	"gossipnode/config/settings"
	log "gossipnode/logging"

	"github.com/JupiterMetaLabs/ion"
)

// ErrLow is returned (wrapped) when a watched volume is below the threshold.
// It is retryable: nothing was written, and the block applies once space is
// freed.
var ErrLow = errors.New("disk space below storage.min_free_mb")

// Volume is one watched path and the free space on its filesystem.
type Volume struct {
	Path    string // as configured
	Checked string // the existing path actually measured (nearest existing ancestor)
	FreeMB  uint64
	Err     error // set when the volume could not be read; the path is then skipped
}

// Seams for tests.
var (
	freeBytesFn = freeBytes
	nowFn       = time.Now
	sendAlertFn = sendAlert
	loggerFn    = func() *ion.Ion {
		l, err := log.NewAsyncLogger().Get().NamedLogger(log.BlockProcessing, "")
		if err != nil {
			return nil
		}
		return l.GetNamedLogger()
	}
)

// Re-log and re-alert intervals while a volume stays low.
const (
	relogEvery   = time.Minute
	realertEvery = 15 * time.Minute
)

var state struct {
	mu          sync.Mutex
	low         bool
	lastLog     time.Time
	lastAlert   time.Time
	warnedPaths map[string]bool
}

// Check returns nil when every watched volume has at least storage.min_free_mb
// free (or the guard is disabled), and an error wrapping ErrLow otherwise.
// Cheap: one statfs per watched path.
func Check() error {
	if !settings.IsLoaded() {
		return nil // tests and tools without settings; production loads them at boot
	}
	return checkWith(settings.Get())
}

func checkWith(cfg *settings.NodeConfig) error {
	minMB := cfg.Storage.MinFreeMB
	if minMB == 0 {
		return nil
	}
	vols := Measure(WatchedPaths(cfg))
	low := lowest(vols)
	return transition(low, minMB, vols)
}

// WatchedPaths lists the paths whose volumes are checked, without duplicates,
// in a stable order: where block data is written. thebe.kv_path always; the
// CDC event log and dead-letter file only when CDC is enabled; then
// storage.watch_paths. Not checkpoint.floor_file: only a tiny file is written
// there, and its default (/opt/jmdn) may sit on a small root disk on a host
// whose data lives elsewhere.
func WatchedPaths(cfg *settings.NodeConfig) []string {
	cand := []string{cfg.Thebe.KVPath}
	if cfg.Thebe.CDC.Enabled {
		cand = append(cand, cfg.Thebe.CDC.LogPath, cfg.Thebe.CDC.DLQPath)
	}
	cand = append(cand, cfg.Storage.WatchPaths...)
	seen := map[string]bool{}
	var out []string
	for _, p := range cand {
		p = strings.TrimSpace(p)
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	return out
}

// Measure reads the free space on each path's volume. A path that does not
// exist yet (a KV directory before first start, a file not yet written) is
// measured at its nearest existing ancestor.
func Measure(paths []string) []Volume {
	vols := make([]Volume, 0, len(paths))
	for _, p := range paths {
		v := Volume{Path: p}
		v.Checked, v.Err = nearestExisting(p)
		if v.Err == nil {
			var b uint64
			b, v.Err = freeBytesFn(v.Checked)
			v.FreeMB = b >> 20
		}
		vols = append(vols, v)
	}
	return vols
}

func nearestExisting(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	for cur := abs; ; {
		if _, err := os.Stat(cur); err == nil {
			return cur, nil
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", fmt.Errorf("no existing ancestor of %s", abs)
		}
		cur = parent
	}
}

// lowest returns the readable volume with the least free space, or nil.
func lowest(vols []Volume) *Volume {
	var min *Volume
	for i := range vols {
		v := &vols[i]
		if v.Err != nil {
			continue
		}
		if min == nil || v.FreeMB < min.FreeMB {
			min = v
		}
	}
	return min
}

func transition(low *Volume, minMB uint64, vols []Volume) error {
	state.mu.Lock()
	defer state.mu.Unlock()
	now := nowFn()
	l := loggerFn()
	ctx := context.Background()

	for _, v := range vols {
		if v.Err == nil {
			continue
		}
		if state.warnedPaths == nil {
			state.warnedPaths = map[string]bool{}
		}
		if !state.warnedPaths[v.Path] && l != nil {
			l.Warn(ctx, "disk guard: cannot read the volume of a watched path; skipping it",
				ion.String("path", v.Path), ion.String("error", v.Err.Error()))
		}
		state.warnedPaths[v.Path] = true
	}

	if low == nil || low.FreeMB >= minMB {
		if state.low {
			state.low = false
			if l != nil {
				l.Info(ctx, "disk guard: free space recovered; block apply resumes",
					ion.Uint64("min_free_mb", minMB))
			}
			sendAlertFn(ctx, false, nil, minMB)
		}
		return nil
	}

	err := fmt.Errorf("%w: %s has %d MiB free (volume of %s), threshold %d MiB",
		ErrLow, low.Checked, low.FreeMB, low.Path, minMB)
	if !state.low || now.Sub(state.lastLog) >= relogEvery {
		if l != nil {
			l.Error(ctx, "disk guard: refusing block apply until disk space is freed; this node falls behind and catches up after", err,
				ion.String("path", low.Path), ion.Uint64("free_mb", low.FreeMB), ion.Uint64("min_free_mb", minMB))
		}
		state.lastLog = now
	}
	if !state.low || now.Sub(state.lastAlert) >= realertEvery {
		sendAlertFn(ctx, true, low, minMB)
		state.lastAlert = now
	}
	state.low = true
	return err
}

// Alert names (Telegram alerts flow; delivered only where alerts are configured).
const (
	AlertLow       = "Disk Guard: block apply refused, disk space low"
	AlertRecovered = "Disk Guard: disk space recovered, block apply resumed"
)

func sendAlert(ctx context.Context, low bool, v *Volume, minMB uint64) {
	b := Alerts.NewAlertBuilder(ctx).Label("min_free_mb", fmt.Sprintf("%d", minMB))
	if host, err := os.Hostname(); err == nil {
		b = b.Label("host", host)
	}
	if low {
		b.AlertName(AlertLow).
			Status(Alerts.AlertStatusError).
			Severity(Alerts.SeverityError).
			Description("Block apply is refused until disk space is freed. On the sequencer this pauses block production.").
			Label("path", v.Path).
			Label("free_mb", fmt.Sprintf("%d", v.FreeMB)).
			Send()
		return
	}
	b.AlertName(AlertRecovered).
		Status(Alerts.AlertStatusSuccess).
		Severity(Alerts.SeveritySuccess).
		Description("Free space is back above the threshold; block apply resumed.").
		Send()
}

// Describe returns a one-line summary of what is watched, for the boot log.
func Describe(cfg *settings.NodeConfig) string {
	if cfg.Storage.MinFreeMB == 0 {
		return "disabled (storage.min_free_mb: 0)"
	}
	vols := Measure(WatchedPaths(cfg))
	parts := make([]string, 0, len(vols))
	for _, v := range vols {
		if v.Err != nil {
			parts = append(parts, fmt.Sprintf("%s (unreadable: %v)", v.Path, v.Err))
			continue
		}
		parts = append(parts, fmt.Sprintf("%s (%d MiB free)", v.Path, v.FreeMB))
	}
	sort.Strings(parts)
	return fmt.Sprintf("threshold %d MiB; watching %s", cfg.Storage.MinFreeMB, strings.Join(parts, ", "))
}

type bypassKey struct{}

// WithBypass marks ctx so Bypassed reports true. Only for completing a block
// that is ALREADY applied (its transactions committed, its store pending):
// refusing that completion would strand state no peer has and halt the node,
// which is worse than writing one block with the headroom the threshold keeps.
func WithBypass(ctx context.Context) context.Context {
	return context.WithValue(ctx, bypassKey{}, true)
}

// Bypassed reports whether ctx was marked by WithBypass.
func Bypassed(ctx context.Context) bool {
	b, _ := ctx.Value(bypassKey{}).(bool)
	return b
}
