package MessagePassing

import (
	"testing"

	"gossipnode/config"
	AVCStruct "gossipnode/config/PubSubMessages"

	"github.com/ethereum/go-ethereum/common"
)

// A member syncs with the round's committee: k(p) when the hook reports one,
// config.MaxMainPeers when it reports 0, or for a block it does not know.
func TestRoundCommitteeSizeFor(t *testing.T) {
	prev := committeeSizeForBlockFn
	t.Cleanup(func() { committeeSizeForBlockFn = prev })
	hash := common.HexToHash("0x9a9a").Hex()
	(&AVCStruct.ConsensusMessage{ZKBlock: &config.ZKBlock{BlockNumber: 900, Period: 20, BlockHash: common.HexToHash(hash)}}).SetGloalVarCacheConsensusMessage()

	committeeSizeForBlockFn = func(b *config.ZKBlock) (int, error) {
		if b.Period >= 10 {
			return 27, nil
		}
		return 0, nil
	}
	if got := roundCommitteeSizeFor(hash); got != 27 {
		t.Fatalf("growth round: %d, want 27", got)
	}
	if got := roundCommitteeSizeFor(common.HexToHash("0xdead").Hex()); got != config.MaxMainPeers {
		t.Fatalf("unknown block: %d, want %d", got, config.MaxMainPeers)
	}
	committeeSizeForBlockFn = func(*config.ZKBlock) (int, error) { return 0, nil }
	if got := roundCommitteeSizeFor(hash); got != config.MaxMainPeers {
		t.Fatalf("growth off: %d, want %d", got, config.MaxMainPeers)
	}
}
