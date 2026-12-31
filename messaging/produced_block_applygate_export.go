//go:build applygate

package messaging

import (
	"context"
	"time"

	"gossipnode/config"
)

// ProduceBlockForTest applies, stores and commits a certified block as the
// producer does (ProcessBlockLocally after the certificate check). For applygate
// tests only.
func ProduceBlockForTest(block *config.ZKBlock) error {
	if err := applyProducedBlock(context.Background(), block); err != nil {
		return err
	}
	commitProducedTip(context.Background(), block)
	return nil
}

// ResetProducerForRestartTest forgets the process state a restart loses and makes
// retries immediate.
func ResetProducerForRestartTest() {
	unclearedProducedBlock.Store(nil)
	keptBlockRetryDelay = time.Millisecond
}
