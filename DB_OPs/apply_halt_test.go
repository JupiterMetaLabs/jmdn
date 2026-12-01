package DB_OPs

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"unicode/utf8"

	"gossipnode/DB_OPs/store"
)

// haltKV is a sync-KV fake whose writes can be made to fail like a full disk.
type haltKV struct {
	store.ThebeHandle
	mu      sync.Mutex
	kv      map[string][]byte
	full    bool
	readErr error
}

func (h *haltKV) PutSyncKV(key string, value []byte) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.full {
		return syscall.ENOSPC
	}
	h.kv[key] = append([]byte(nil), value...)
	return nil
}

func (h *haltKV) GetSyncKV(key string) ([]byte, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.readErr != nil {
		return nil, h.readErr
	}
	return h.kv[key], nil
}

func setupHalt(t *testing.T) (*haltKV, string) {
	t.Helper()
	h := &haltKV{kv: map[string][]byte{}}
	SetGlobalHandle(h)
	path := filepath.Join(t.TempDir(), "block-apply-halt")
	SetApplyHaltFile(path)
	t.Cleanup(func() { SetGlobalHandle(nil); SetApplyHaltFile("") })
	if err := PrepareApplyHaltFile(); err != nil {
		t.Fatalf("prepare: %v", err)
	}
	return h, path
}

// Boot allocates the file at its full size and it reads as "not halted".
func TestApplyHaltFile_PreparedAtFullSize(t *testing.T) {
	_, path := setupHalt(t)
	fi, err := os.Stat(path)
	if err != nil || fi.Size() != applyHaltFileSize {
		t.Fatalf("halt file: %v, size %d; want %d bytes", err, fi.Size(), applyHaltFileSize)
	}
	if r, err := RecordedApplyHalt(); err != nil || r != "" {
		t.Fatalf("fresh node: %q, %v", r, err)
	}
}

// F2: the KV write fails (full disk), the file record still lands, and a
// "restart" (a fresh read) still sees the halt.
func TestApplyHalt_SurvivesFullDiskViaFile(t *testing.T) {
	h, path := setupHalt(t)
	h.full = true
	if err := RecordApplyHalt("block 9 failed after contract commit"); err != nil {
		t.Fatalf("record with a full KV must still succeed via the file: %v", err)
	}
	if got, err := RecordedApplyHalt(); err != nil || got != "block 9 failed after contract commit" {
		t.Fatalf("after restart: %q, %v", got, err)
	}
	if fi, _ := os.Stat(path); fi.Size() != applyHaltFileSize {
		t.Fatalf("file grew to %d bytes; must be overwritten in place", fi.Size())
	}

	h.full = false
	if err := ClearRecordedApplyHalt(); err != nil {
		t.Fatalf("clear: %v", err)
	}
	if got, err := RecordedApplyHalt(); err != nil || got != "" {
		t.Fatalf("after clear: %q, %v", got, err)
	}
}

// Both records failing is an error (the caller keeps retrying).
func TestApplyHalt_BothRecordsFail(t *testing.T) {
	h, path := setupHalt(t)
	h.full = true
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := RecordApplyHalt("x"); err == nil {
		t.Fatal("want an error when neither record could be written")
	}
}

// The halt file is never created by a record (only at boot): a missing file
// is "no record", not a fresh place to write to.
func TestApplyHalt_MissingFileIsNoRecord(t *testing.T) {
	h, path := setupHalt(t)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := RecordApplyHalt("kv only"); err != nil {
		t.Fatalf("KV still works: %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("record created the file: %v", err)
	}
	if got, _ := RecordedApplyHalt(); got != "kv only" {
		t.Fatalf("got %q", got)
	}
	h.kv[applyHaltKey] = nil
	if got, err := RecordedApplyHalt(); err != nil || got != "" {
		t.Fatalf("no records: %q, %v", got, err)
	}
}

// A file that is not a halt record fails closed; a KV read error too.
func TestApplyHalt_UnreadableRecordsFailClosed(t *testing.T) {
	h, path := setupHalt(t)
	if err := os.WriteFile(path, []byte("garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := RecordedApplyHalt(); err == nil {
		t.Fatal("corrupt halt file must be an error")
	}
	h.readErr = errors.New("kv unavailable")
	if _, err := RecordedApplyHalt(); err == nil || !strings.Contains(err.Error(), "kv unavailable") {
		t.Fatalf("KV read error: %v", err)
	}
}

// Prepare keeps an existing record (a halt recorded before a restart) and
// restores the full size.
func TestPrepareApplyHaltFile_KeepsRecord(t *testing.T) {
	h, path := setupHalt(t)
	h.full = true
	if err := RecordApplyHalt("kept across restart"); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, 100); err != nil { // damaged size, record intact
		t.Fatal(err)
	}
	if err := PrepareApplyHaltFile(); err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if got, _ := readHaltFile(path); got != "kept across restart" {
		t.Fatalf("record lost: %q", got)
	}
	if fi, _ := os.Stat(path); fi.Size() != applyHaltFileSize {
		t.Fatalf("size %d after prepare", fi.Size())
	}
}

// A reason longer than the file is truncated, never an overflow.
func TestApplyHalt_LongReasonFits(t *testing.T) {
	h, _ := setupHalt(t)
	h.full = true
	long := strings.Repeat("\"x", 5000)
	if err := RecordApplyHalt(long); err != nil {
		t.Fatalf("record: %v", err)
	}
	got, err := RecordedApplyHalt()
	if err != nil || got == "" || len(got) >= applyHaltFileSize {
		t.Fatalf("long reason: len %d, %v", len(got), err)
	}
}

func TestDefaultApplyHaltFile(t *testing.T) {
	if got := DefaultApplyHaltFile("/opt/jmdn/DB"); got != "/opt/jmdn/block-apply-halt" {
		t.Fatalf("got %s", got)
	}
	if got := DefaultApplyHaltFile("/opt/jmdn/DB/"); got != "/opt/jmdn/block-apply-halt" {
		t.Fatalf("trailing slash: got %s", got)
	}
	if DefaultApplyHaltFile("") != "" {
		t.Fatal("empty kv path must disable the file")
	}
}

// On a real full filesystem the in-place overwrite still lands. Opt-in: point
// JMDN_TEST_FULL_DISK_DIR at an empty directory on a small, disposable
// filesystem (e.g. a 16 MiB ext4 loop mount); the test fills it completely.
//
//	JMDN_TEST_FULL_DISK_DIR=/mnt/tiny go test ./DB_OPs/ -run TestApplyHalt_RealFullDisk -v
func TestApplyHalt_RealFullDisk(t *testing.T) {
	dir := os.Getenv("JMDN_TEST_FULL_DISK_DIR")
	if dir == "" {
		t.Skip("set JMDN_TEST_FULL_DISK_DIR to a directory on a small disposable filesystem")
	}
	h := &haltKV{kv: map[string][]byte{}, full: true}
	SetGlobalHandle(h)
	path := filepath.Join(dir, "block-apply-halt")
	SetApplyHaltFile(path)
	filler := filepath.Join(dir, "filler")
	t.Cleanup(func() {
		SetGlobalHandle(nil)
		SetApplyHaltFile("")
		_ = os.Remove(filler)
		_ = os.Remove(path)
	})
	if err := PrepareApplyHaltFile(); err != nil {
		t.Fatalf("prepare: %v", err)
	}

	// Fill the filesystem until a write fails with ENOSPC.
	f, err := os.Create(filler)
	if err != nil {
		t.Fatal(err)
	}
	chunk := make([]byte, 64<<10)
	for {
		if _, err := f.Write(chunk); err != nil {
			if !errors.Is(err, syscall.ENOSPC) {
				t.Fatalf("filling: %v", err)
			}
			break
		}
	}
	_ = f.Sync()
	_ = f.Close()
	if err := os.WriteFile(filepath.Join(dir, "probe"), []byte("x"), 0o600); err == nil {
		_ = os.Remove(filepath.Join(dir, "probe"))
		// Tiny files may still fit in inline/reserved space; that's fine.
	}

	if err := RecordApplyHalt("recorded on a full disk"); err != nil {
		t.Fatalf("record on a full disk: %v", err)
	}
	got, err := RecordedApplyHalt()
	if err != nil || got != "recorded on a full disk" {
		t.Fatalf("read back: %q, %v", got, err)
	}
}

// The boot log reads the file's own record.
func TestRecordedApplyHaltFile(t *testing.T) {
	h, path := setupHalt(t)
	if r, err := RecordedApplyHaltFile(); err != nil || r != "" {
		t.Fatalf("fresh: %q, %v", r, err)
	}
	h.full = true
	if err := RecordApplyHalt("in the file"); err != nil {
		t.Fatal(err)
	}
	if r, err := RecordedApplyHaltFile(); err != nil || r != "in the file" {
		t.Fatalf("recorded: %q, %v", r, err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if r, err := RecordedApplyHaltFile(); err != nil || r != "" {
		t.Fatalf("missing file: %q, %v", r, err)
	}
}

// A reason that escaping grows past the file, even after one halving, still
// round-trips as a parseable record (control bytes escape to six bytes each).
func TestApplyHalt_EscapeHeavyReasonRoundTrips(t *testing.T) {
	for _, reason := range []string{
		strings.Repeat("\x01", 1000),
		strings.Repeat("\x01", 5000),
		strings.Repeat("é\x02", 3000), // multi-byte characters are not split
	} {
		buf, err := encodeHaltFile(reason)
		if err != nil {
			t.Fatalf("encode: %v", err)
		}
		if len(buf) != applyHaltFileSize {
			t.Fatalf("size %d", len(buf))
		}
		path := filepath.Join(t.TempDir(), "block-apply-halt")
		if err := os.WriteFile(path, buf, 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := readHaltFile(path)
		if err != nil {
			t.Fatalf("len %d: record does not parse: %v", len(reason), err)
		}
		if got == "" || !strings.HasPrefix(reason, got) || !utf8.ValidString(got) {
			t.Fatalf("len %d: got %d bytes, not a valid prefix", len(reason), len(got))
		}
	}
}

// A file left all NUL by a crash during creation is no record; a record cut
// short by NULs still fails closed.
func TestApplyHalt_NULFileIsNoRecord(t *testing.T) {
	_, path := setupHalt(t)
	if err := os.WriteFile(path, make([]byte, applyHaltFileSize), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := RecordedApplyHalt(); err != nil || got != "" {
		t.Fatalf("NUL file: %q, %v", got, err)
	}
	torn := make([]byte, applyHaltFileSize)
	copy(torn, `{"reason":"half`)
	if err := os.WriteFile(path, torn, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := RecordedApplyHalt(); err == nil {
		t.Fatal("torn record must be an error")
	}
}
