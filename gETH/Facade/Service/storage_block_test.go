package Service

import (
	"context"
	"errors"
	"strings"
	"testing"
)

const zeroWord = "0x0000000000000000000000000000000000000000000000000000000000000000"

// eth_getStorageAt answers the head only: latest/pending/omitted/the tip's
// number are served; a past block or one above the tip is an error, never
// head storage presented as history.
func TestGetStorageAt_BlockParameter(t *testing.T) {
	prevTip := latestBlockNumberFn
	t.Cleanup(func() { latestBlockNumberFn = prevTip })
	latestBlockNumberFn = func(context.Context) (uint64, error) { return 10, nil }
	s := &ServiceImpl{} // no contract client: head storage reads as zero

	for _, b := range []string{"latest", "pending", "", "0xa", "0x0a"} {
		got, err := s.GetStorageAt(context.Background(), "0x01", "0x0", b)
		if err != nil || got != zeroWord {
			t.Errorf("%q: got %q, %v; want the head value", b, got, err)
		}
	}
	for _, c := range []struct{ block, want string }{
		{"0x9", "not available"},
		{"earliest", "not available"},
		{"0xb", "not found"},
		{"0x-1", "invalid block number"},
		{"9", "invalid block number"},
	} {
		got, err := s.GetStorageAt(context.Background(), "0x01", "0x0", c.block)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q: got %q, %v; want an error containing %q", c.block, got, err, c.want)
		}
	}

	latestBlockNumberFn = func(context.Context) (uint64, error) { return 0, errors.New("tip unavailable") }
	if got, err := s.GetStorageAt(context.Background(), "0x01", "0x0", "0x5"); err == nil {
		t.Fatalf("unreadable tip: got %q, want an error", got)
	}
}
