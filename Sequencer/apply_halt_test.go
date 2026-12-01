package Sequencer

import (
	"errors"
	"fmt"
	"testing"

	thebedb "github.com/JupiterMetaLabs/ThebeDB"

	"gossipnode/DB_OPs"
	"gossipnode/DB_OPs/store"
	"gossipnode/config"
	"gossipnode/messaging/BlockProcessing"
	"gossipnode/pkg/diskguard"
)

// haltRecordStore holds a recorded block-apply halt and nothing else.
type haltRecordStore struct {
	store.ThebeHandle
	reason string
}

func (h *haltRecordStore) GetSyncKV(string) ([]byte, error) { return []byte(h.reason), nil }
func (h *haltRecordStore) PutSyncKV(_ string, v []byte) error {
	h.reason = string(v)
	return nil
}

// A node whose block apply is halted does not start a consensus round.
func TestStart_RefusesWhileApplyHalted(t *testing.T) {
	DB_OPs.SetGlobalHandle(&haltRecordStore{reason: "block 8 failed after committing contract state"})
	t.Cleanup(func() { DB_OPs.SetGlobalHandle(nil) })
	// The halt is process-wide: lift it so no later test in this package is
	// refused (cleanups run last-in first-out, so the store is still set).
	t.Cleanup(func() {
		if _, err := BlockProcessing.ClearApplyHalt(); err != nil {
			t.Errorf("clear the halt: %v", err)
		}
	})

	err := (&Consensus{}).Start(&config.ZKBlock{BlockNumber: 9})
	if !errors.Is(err, BlockProcessing.ErrApplyHalted) {
		t.Fatalf("want ErrApplyHalted before any round starts, got %v", err)
	}
}

// With the disk guard tripping, Start refuses before any round begins: no
// vote request, nothing for the committee to certify. (A zero Consensus would
// panic past this point, so returning the error proves nothing else ran.)
func TestStart_RefusesWhileDiskLow(t *testing.T) {
	DB_OPs.SetGlobalHandle(&haltRecordStore{})
	t.Cleanup(func() { DB_OPs.SetGlobalHandle(nil) })
	calls := 0
	prev := startDiskCheck
	startDiskCheck = func() error {
		calls++
		return fmt.Errorf("%w: test volume", diskguard.ErrLow)
	}
	t.Cleanup(func() { startDiskCheck = prev })

	err := (&Consensus{}).Start(&config.ZKBlock{BlockNumber: 9})
	if !errors.Is(err, diskguard.ErrLow) || calls != 1 {
		t.Fatalf("want ErrLow from one guard call before any round starts, got %v (calls %d)", err, calls)
	}
}

// A store latched as diverged halts block apply and Start refuses before any
// round begins.
func TestStart_RefusesWhileStoreDiverged(t *testing.T) {
	DB_OPs.SetGlobalHandle(&haltRecordStore{})
	t.Cleanup(func() { DB_OPs.SetGlobalHandle(nil) })
	t.Cleanup(func() {
		if _, err := BlockProcessing.ClearApplyHalt(); err != nil {
			t.Errorf("clear the halt: %v", err)
		}
	})
	DB_OPs.SetStoreDivergedCheck(func() error { return fmt.Errorf("%w: seq 41", thebedb.ErrDiverged) })
	t.Cleanup(func() { DB_OPs.SetStoreDivergedCheck(nil) })
	prev := startDiskCheck
	startDiskCheck = func() error { t.Fatal("disk guard reached: the divergence refusal must come first"); return nil }
	t.Cleanup(func() { startDiskCheck = prev })

	err := (&Consensus{}).Start(&config.ZKBlock{BlockNumber: 9})
	if !errors.Is(err, thebedb.ErrDiverged) || !errors.Is(err, BlockProcessing.ErrApplyHalted) {
		t.Fatalf("want ErrApplyHalted wrapping thebedb.ErrDiverged before any round starts, got %v", err)
	}
}
