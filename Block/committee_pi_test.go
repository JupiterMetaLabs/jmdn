package Block

import (
	"testing"

	blssign "gossipnode/AVC/BLS/bls-sign"
	"gossipnode/Security"
	"gossipnode/config"
	"gossipnode/messaging"
)

// W2: from seed_v2_from_height the proposal carries pi for its height and
// period; below it, none. pi is outside the ConsensusHash.
func TestAttachAVCConsensusFields_StampsPiFromSeedV2(t *testing.T) {
	resetSlotAndPeriodStores(t)
	messaging.DefaultSlotStore.AdvanceOnCommit(0)
	messaging.DefaultSlotStore.AdvanceOnCommit(1)

	var priv, pub []byte
	for i := 0; i < 16 && priv == nil; i++ {
		priv, pub, _ = blssign.GenerateBLSKeyPairFromRawPrivKey([]byte{byte(i), 'w', '2'})
	}
	t.Cleanup(messaging.SetSequencerKeyForTest(priv, pub))

	t.Cleanup(messaging.SetSeedV2FromHeightForTest(3))
	below := &config.ZKBlock{BlockNumber: 2}
	if err := attachAVCConsensusFields(below); err != nil {
		t.Fatal(err)
	}
	if len(below.CommitteePi) != 0 {
		t.Fatal("no pi below seed_v2_from_height")
	}

	t.Cleanup(messaging.SetSeedV2FromHeightForTest(2))
	block := &config.ZKBlock{BlockNumber: 2}
	if err := attachAVCConsensusFields(block); err != nil {
		t.Fatal(err)
	}
	if err := messaging.CheckBlockPi(block); err != nil {
		t.Fatalf("the proposal must carry a valid pi: %v", err)
	}
	withPi := Security.RecomputeBlockHashWithConsensusFields(block)
	block.CommitteePi = nil
	if Security.RecomputeBlockHashWithConsensusFields(block) != withPi {
		t.Fatal("pi must not be in the ConsensusHash")
	}
}
