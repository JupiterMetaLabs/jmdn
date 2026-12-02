package DB_OPs

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"unicode/utf8"

	"gossipnode/DB_OPs/thebegateway"
)

// applyHaltKey records why block apply is halted on this node (see
// BlockProcessing.ErrApplyHalted). It lives in the node's own sync KV, so it
// survives a restart and goes away with a wipe of the node's store. The halt
// file below does NOT go away with that wipe: a rebuild removes it too
// (docs/block-apply-halt.md, "How to recover").
const applyHaltKey = "block_apply_halt"

// THE HALT FILE (2026-11-30 incident, F2). The KV record above is a new write.
// When the disk is full that write fails, the halt lives only in memory, and a
// restart lifts it: the node then applies blocks on top of partial state.
//
// So the halt is also written to a small file whose space is allocated at boot
// (PrepareApplyHaltFile): a fixed-size record overwritten in place, which needs
// no new blocks. Likely, on ext4 and xfs, an in-place overwrite of allocated
// blocks succeeds on a full disk; on copy-on-write filesystems (btrfs, zfs) it
// can still fail. Either record being present means halted.
const applyHaltFileSize = 4096

var applyHaltFile struct {
	sync.Mutex
	path string
}

// haltFileRecord is the halt file's content, padded with spaces to
// applyHaltFileSize. An all-space file is "not halted".
type haltFileRecord struct {
	Reason string `json:"reason"`
}

// SetApplyHaltFile sets the halt file path ("" disables the file).
func SetApplyHaltFile(path string) {
	applyHaltFile.Lock()
	applyHaltFile.path = path
	applyHaltFile.Unlock()
}

func haltFilePath() string {
	applyHaltFile.Lock()
	defer applyHaltFile.Unlock()
	return applyHaltFile.path
}

// DefaultApplyHaltFile derives the halt file path from the KV path: a file
// named block-apply-halt next to the KV directory (same volume as the data).
func DefaultApplyHaltFile(kvPath string) string {
	if kvPath == "" {
		return ""
	}
	abs, err := filepath.Abs(kvPath)
	if err != nil {
		return ""
	}
	return filepath.Join(filepath.Dir(filepath.Clean(abs)), "block-apply-halt")
}

// PrepareApplyHaltFile makes sure the halt file exists at its full size, so a
// later halt is an in-place overwrite. An existing record is kept.
func PrepareApplyHaltFile() error {
	path := haltFilePath()
	if path == "" {
		return nil
	}
	reason, err := readHaltFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("prepare apply-halt file: %w", err)
	}
	if err == nil {
		if fi, serr := os.Stat(path); serr == nil && fi.Size() == applyHaltFileSize {
			return nil
		}
	}
	return writeHaltFile(path, reason, true)
}

func encodeHaltFile(reason string) ([]byte, error) {
	buf := bytes.Repeat([]byte{' '}, applyHaltFileSize)
	if reason == "" {
		return buf, nil
	}
	// Leave room for the JSON envelope; a reason is a log-length string.
	// Escaping can grow a reason up to six times (a control byte becomes
	// \u00XX), so shorten until the record fits rather than cutting it
	// once: a record cut at the file's end would not parse.
	reason = truncateUTF8(reason, applyHaltFileSize-256)
	for {
		b, err := json.Marshal(haltFileRecord{Reason: reason})
		if err != nil {
			return nil, err
		}
		if len(b) < applyHaltFileSize {
			copy(buf, b)
			return buf, nil
		}
		reason = truncateUTF8(reason, len(reason)/2)
	}
}

// truncateUTF8 cuts s to at most n bytes without splitting a character.
func truncateUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// writeHaltFile overwrites the record in place (create: allowed to create the
// file, at boot only) and syncs it.
func writeHaltFile(path, reason string, create bool) error {
	buf, err := encodeHaltFile(reason)
	if err != nil {
		return err
	}
	flags := os.O_WRONLY
	if create {
		flags |= os.O_CREATE
	}
	f, err := os.OpenFile(path, flags, 0o600) //nolint:gosec // operator-configured path under the node's data directory
	if err != nil {
		return err
	}
	if _, err := f.WriteAt(buf, 0); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if create {
		// Make the new directory entry durable too.
		if d, derr := os.Open(filepath.Dir(path)); derr == nil {
			_ = d.Sync()
			_ = d.Close()
		}
	}
	return nil
}

// readHaltFile returns the recorded reason ("" when none), or an error wrapping
// os.ErrNotExist when the file is missing.
func readHaltFile(path string) (string, error) {
	f, err := os.Open(path) //nolint:gosec // operator-configured path under the node's data directory
	if err != nil {
		return "", err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, applyHaltFileSize+1))
	if err != nil {
		return "", err
	}
	// The file only ever holds spaces or a record padded with spaces. NUL
	// bytes can only come from a crash while boot was creating it (the
	// blocks were allocated but the spaces never landed): that is no record,
	// not a corrupt one, or the node would refuse every block until an
	// operator removed the file. A torn record still fails to parse.
	trimmed := bytes.Trim(raw, " \t\r\n\x00")
	if len(trimmed) == 0 {
		return "", nil
	}
	var rec haltFileRecord
	if err := json.Unmarshal(trimmed, &rec); err != nil {
		return "", fmt.Errorf("apply-halt file %s is not a halt record: %w", path, err)
	}
	return rec.Reason, nil
}

// RecordedApplyHaltFile returns the halt file's recorded reason ("" when none,
// or when no file is configured or present). For the boot log.
func RecordedApplyHaltFile() (string, error) {
	path := haltFilePath()
	if path == "" {
		return "", nil
	}
	reason, err := readHaltFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	return reason, err
}

// RecordApplyHalt records that block apply is halted, and why: in the sync KV
// and in the halt file. It succeeds when either record was written, since one
// is enough for a restart to keep the halt; it fails only when both failed.
func RecordApplyHalt(reason string) error {
	var kvErr, fileErr error
	if h, err := getHandle(nil); err != nil {
		kvErr = err
	} else {
		kvErr = h.PutSyncKV(applyHaltKey, []byte(reason))
	}
	if path := haltFilePath(); path != "" {
		fileErr = writeHaltFile(path, reason, false)
	} else {
		fileErr = errors.New("no apply-halt file configured")
	}
	if kvErr != nil && fileErr != nil {
		return fmt.Errorf("record apply halt: kv: %w; file: %w", kvErr, fileErr)
	}
	return nil
}

// RecordApplyHaltAtBoot records a block-apply halt before the store's handle
// exists: main calls it when thebedb.New refuses the store as diverged, so a
// binary that predates that check (a rollback target) still finds a halt and
// applies nothing. It writes the sync KV record straight to the KV store (the
// key PutSyncKV uses) and the halt file at haltFile, which it may create (boot
// only). An existing record in either place is kept, not overwritten. It
// succeeds when either record holds a halt afterwards.
func RecordApplyHaltAtBoot(store thebegateway.ThebeKVStore, haltFile, reason string) error {
	var kvErr, fileErr error
	if store == nil {
		kvErr = errors.New("no KV store")
	} else if raw, err := store.Get(thebegateway.SyncKVKey(applyHaltKey)); err == nil && len(raw) > 0 {
		kvErr = nil // already recorded
	} else {
		kvErr = store.PutDerived(thebegateway.SyncKVKey(applyHaltKey), []byte(reason))
	}
	SetApplyHaltFile(haltFile)
	if haltFile == "" {
		fileErr = errors.New("no apply-halt file configured")
	} else if fileErr = PrepareApplyHaltFile(); fileErr == nil {
		if prev, rerr := readHaltFile(haltFile); rerr != nil {
			fileErr = rerr
		} else if prev == "" {
			fileErr = writeHaltFile(haltFile, reason, false)
		}
	}
	if kvErr != nil && fileErr != nil {
		return fmt.Errorf("record apply halt at boot: kv: %w; file: %w", kvErr, fileErr)
	}
	return nil
}

// RecordedApplyHalt returns the recorded halt reason, or "" when none is. The
// KV record wins when both hold one. A missing halt file is "no record"; an
// unreadable store or file is an error (callers fail closed).
func RecordedApplyHalt() (string, error) {
	h, err := getHandle(nil)
	if err != nil {
		return "", fmt.Errorf("read apply halt: %w", err)
	}
	raw, err := h.GetSyncKV(applyHaltKey)
	if err != nil && !IsNotFound(err) {
		return "", fmt.Errorf("read apply halt: %w", err)
	}
	if len(raw) > 0 {
		return string(raw), nil
	}
	if path := haltFilePath(); path != "" {
		reason, ferr := readHaltFile(path)
		if ferr != nil && !errors.Is(ferr, os.ErrNotExist) {
			return "", fmt.Errorf("read apply halt: %w", ferr)
		}
		return reason, nil
	}
	return "", nil
}

// ClearRecordedApplyHalt erases both halt records.
func ClearRecordedApplyHalt() error {
	h, err := getHandle(nil)
	if err != nil {
		return fmt.Errorf("clear apply halt: %w", err)
	}
	if err := h.PutSyncKV(applyHaltKey, []byte{}); err != nil {
		return fmt.Errorf("clear apply halt: %w", err)
	}
	if path := haltFilePath(); path != "" {
		if err := writeHaltFile(path, "", false); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("clear apply halt file: %w", err)
		}
	}
	return nil
}
