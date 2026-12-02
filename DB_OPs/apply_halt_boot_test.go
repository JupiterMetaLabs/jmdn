package DB_OPs

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"gossipnode/DB_OPs/thebegateway"
)

// mapKV is an in-memory thebegateway.ThebeKVStore.
type mapKV struct {
	m       map[string][]byte
	failPut bool
}

func (k *mapKV) PutWorm(key, value []byte) error { return k.PutDerived(key, value) }
func (k *mapKV) PutDerived(key, value []byte) error {
	if k.failPut {
		return errors.New("no space left on device")
	}
	k.m[string(key)] = append([]byte(nil), value...)
	return nil
}
func (k *mapKV) Get(key []byte) ([]byte, error) {
	v, ok := k.m[string(key)]
	if !ok {
		return nil, errors.New("key not found")
	}
	return v, nil
}

// The boot record lands in the sync KV under the key the gateway reads (what
// an older binary loads) and in the halt file; existing records are kept.
func TestRecordApplyHaltAtBoot(t *testing.T) {
	t.Cleanup(func() { SetApplyHaltFile("") })
	store := &mapKV{m: map[string][]byte{}}
	file := filepath.Join(t.TempDir(), "block-apply-halt")
	if err := RecordApplyHaltAtBoot(store, file, "store diverged: seq 41"); err != nil {
		t.Fatal(err)
	}
	gw := thebegateway.NewThebeGateway(nil, store, nil, nil)
	if got, err := gw.GetSyncKV(applyHaltKey); err != nil || string(got) != "store diverged: seq 41" {
		t.Fatalf("sync KV as the gateway reads it: %q, %v", got, err)
	}
	if got, err := readHaltFile(file); err != nil || got != "store diverged: seq 41" {
		t.Fatalf("halt file: %q, %v", got, err)
	}

	// A halt recorded earlier (its first reason) is kept in both places.
	if err := RecordApplyHaltAtBoot(store, file, "a second reason"); err != nil {
		t.Fatal(err)
	}
	got, _ := gw.GetSyncKV(applyHaltKey)
	fgot, _ := readHaltFile(file)
	if string(got) != "store diverged: seq 41" || fgot != "store diverged: seq 41" {
		t.Fatalf("existing record overwritten: kv %q, file %q", got, fgot)
	}
}

// Either record is enough; both failing is an error.
func TestRecordApplyHaltAtBoot_OneRecordIsEnough(t *testing.T) {
	t.Cleanup(func() { SetApplyHaltFile("") })
	full := &mapKV{m: map[string][]byte{}, failPut: true}
	file := filepath.Join(t.TempDir(), "block-apply-halt")
	if err := RecordApplyHaltAtBoot(full, file, "diverged"); err != nil {
		t.Fatalf("file alone: %v", err)
	}
	if got, _ := readHaltFile(file); got != "diverged" {
		t.Fatalf("file record %q", got)
	}
	ok := &mapKV{m: map[string][]byte{}}
	if err := RecordApplyHaltAtBoot(ok, "", "diverged"); err != nil {
		t.Fatalf("KV alone: %v", err)
	}
	bad := filepath.Join(t.TempDir(), "missing-dir", "block-apply-halt")
	err := RecordApplyHaltAtBoot(full, bad, "diverged")
	if err == nil || !strings.Contains(err.Error(), "kv:") || !strings.Contains(err.Error(), "file:") {
		t.Fatalf("both failing: %v", err)
	}
}
