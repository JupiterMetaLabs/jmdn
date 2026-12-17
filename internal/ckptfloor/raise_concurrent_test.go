package ckptfloor

import (
	"bytes"
	"path/filepath"
	"sync"
	"testing"
)

// Concurrent raises must leave the highest value in the file.
func TestRaiseConcurrentKeepsHighest(t *testing.T) {
	const n = 40
	for round := 0; round < 10; round++ {
		p := filepath.Join(t.TempDir(), "floor.json")
		var wg sync.WaitGroup
		errs := make(chan error, n)
		for i := 1; i <= n; i++ {
			seq := uint64(i)
			if i%2 == 0 {
				seq = uint64(n + 2 - i)
			}
			wg.Add(1)
			go func(seq uint64) {
				defer wg.Done()
				errs <- Raise(p, 7, seq, bytes.Repeat([]byte{byte(seq)}, 32))
			}(seq)
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatal(err)
			}
		}
		f, ok, err := Load(p)
		if err != nil || !ok {
			t.Fatalf("load: ok=%v err=%v", ok, err)
		}
		if f.Seq != n {
			t.Fatalf("round %d: floor seq = %d, want %d", round, f.Seq, n)
		}
	}
}
