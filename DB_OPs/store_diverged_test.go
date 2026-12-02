package DB_OPs

import (
	"errors"
	"testing"
)

func TestStoreDiverged(t *testing.T) {
	t.Cleanup(func() { SetStoreDivergedCheck(nil) })
	if err := StoreDiverged(); err != nil {
		t.Fatalf("no check installed: %v", err)
	}
	want := errors.New("diverged")
	SetStoreDivergedCheck(func() error { return want })
	if err := StoreDiverged(); !errors.Is(err, want) {
		t.Fatalf("installed check: %v", err)
	}
	SetStoreDivergedCheck(nil)
	if err := StoreDiverged(); err != nil {
		t.Fatalf("removed check: %v", err)
	}
}
