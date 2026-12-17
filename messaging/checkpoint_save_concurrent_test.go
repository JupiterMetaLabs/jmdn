package messaging

import (
	"path/filepath"
	"sync"
	"testing"

	"gossipnode/internal/ckptfloor"

	"github.com/JupiterMetaLabs/ThebeDB/pkg/checkpoint"
)

// Checkpoints saved at the same time from several commit paths must leave the
// latest pointer and the floor at the highest one.
func TestStoreVerifiedCheckpointConcurrentKeepsHighest(t *testing.T) {
	const n = 30
	for round := 0; round < 5; round++ {
		s := newCkptStore(t)
		appendRecords(t, s, n+1) // sequences start at 0
		floor := filepath.Join(t.TempDir(), "floor.json")
		cps := make([]*checkpoint.Checkpoint, 0, n)
		for i := 1; i <= n; i++ {
			seq := uint64(i)
			if i%2 == 0 {
				seq = uint64(n + 2 - i)
			}
			cps = append(cps, checkpointAt(t, s, seq))
		}
		var wg sync.WaitGroup
		errs := make(chan error, n)
		for _, c := range cps {
			wg.Add(1)
			go func(c *checkpoint.Checkpoint) {
				defer wg.Done()
				errs <- storeVerifiedCheckpoint(s, c, acceptAll, floor)
			}(c)
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatal(err)
			}
		}
		latest, ok, err := checkpoint.Latest(s)
		if err != nil || !ok || latest.Seq != n {
			t.Fatalf("round %d: latest = %+v ok=%v err=%v, want seq %d", round, latest, ok, err, n)
		}
		f, ok, err := ckptfloor.Load(floor)
		if err != nil || !ok || f.Seq != n {
			t.Fatalf("round %d: floor = %+v ok=%v err=%v, want seq %d", round, f, ok, err, n)
		}
	}
}
