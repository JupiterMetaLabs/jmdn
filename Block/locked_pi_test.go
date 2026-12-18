package Block

import (
	"testing"

	blssign "gossipnode/AVC/BLS/bls-sign"
	"gossipnode/config"
	"gossipnode/messaging"

	"github.com/ethereum/go-ethereum/common"
)

// W2 + Q1: a locked block re-proposed at a later period carries the new
// period's pi, not the one of the period it was locked at.
func TestAttach_LockedReproposalCarriesTheNewPeriodsPi(t *testing.T) {
	resetSlotAndPeriodStores(t)
	messaging.DefaultSlotStore.AdvanceOnCommit(0)
	messaging.DefaultSlotStore.AdvanceOnCommit(1)
	var priv, pub []byte
	for i := 0; i < 16 && priv == nil; i++ {
		priv, pub, _ = blssign.GenerateBLSKeyPairFromRawPrivKey([]byte{byte(i), 'w', '2'})
	}
	t.Cleanup(messaging.SetSequencerKeyForTest(priv, pub))
	t.Cleanup(messaging.SetSeedV2FromHeightForTest(2))
	t.Cleanup(func(prev uint64) func() { return func() { messaging.SetLockingFromHeightForTest(prev) } }(messaging.SetLockingFromHeightForTest(2)))

	locked := &config.ZKBlock{BlockNumber: 2, Period: 0, BlockHash: common.HexToHash("0x0b")}
	if err := messaging.StampCommitteePi(locked); err != nil {
		t.Fatal(err)
	}
	prevFn := lockedProposalFn
	t.Cleanup(func() { lockedProposalFn = prevFn })
	lockedProposalFn = func(uint64, []byte) (*config.ZKBlock, error) { cp := *locked; return &cp, nil }

	messaging.DefaultProposerPeriods.AdvanceWithTimeoutCertificate(2, 10) // period 10, band 1
	block := &config.ZKBlock{BlockNumber: 2, BlockHash: common.HexToHash("0x0b")}
	if err := attachAVCConsensusFields(block); err != nil {
		t.Fatal(err)
	}
	if block.Period == 0 {
		t.Fatal("test setup: the re-proposal must be at a later period")
	}
	if err := messaging.CheckBlockPi(block); err != nil {
		t.Fatalf("the re-proposal must carry its own period's pi: %v", err)
	}
}
