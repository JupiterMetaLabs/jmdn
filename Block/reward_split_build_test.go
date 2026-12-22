package Block

import (
	"math/big"
	"strings"
	"testing"

	"gossipnode/config"
	"gossipnode/messaging"

	"github.com/ethereum/go-ethereum/common"
)

// The sequencer stamps the FeeRecipients rule of the block's own height:
// nothing below consensus.reward_split_from_height (clearing whatever the block
// arrived with, since only an empty split is accepted there), and from it the
// split messaging.ProposalFeeRecipients derives, which is the value every node
// recomputes on receive and sync.
func TestAttachAVCConsensusFields_RewardSplitByHeight(t *testing.T) {
	resetSlotAndPeriodStores(t)
	t.Cleanup(messaging.SetRewardSplitFromHeightForTest(3))
	reads, tip := 0, uint64(2)
	t.Cleanup(messaging.SetFeeRecipientInputsForTest(
		func(uint64) ([]config.CertSigner, error) {
			reads++
			return []config.CertSigner{{PeerID: "peerA"}}, nil
		},
		func(common.Address) (*big.Int, error) { return new(big.Int), nil },
		func() (uint64, error) { return tip, nil },
	))
	bound := common.HexToAddress("0x1111111111111111111111111111111111111111")
	messaging.SetRewardAddressSource(func() (map[string]string, error) {
		return map[string]string{"peerA": bound.Hex()}, nil
	})
	t.Cleanup(func() { messaging.SetRewardAddressSource(nil) })

	messaging.DefaultSlotStore.AdvanceOnCommit(0)
	messaging.DefaultSlotStore.AdvanceOnCommit(1)
	below := &config.ZKBlock{BlockNumber: 2, FeeRecipients: []config.FeeRecipient{{Addr: bound, Weight: 9}}}
	if err := attachAVCConsensusFields(below); err != nil {
		t.Fatalf("H-1: %v", err)
	}
	if len(below.FeeRecipients) != 0 || reads != 0 {
		t.Fatalf("H-1: want no split and no certifier read, got %+v reads=%d", below.FeeRecipients, reads)
	}

	messaging.DefaultSlotStore.AdvanceOnCommit(2)
	at := &config.ZKBlock{BlockNumber: 3}
	if err := attachAVCConsensusFields(at); err != nil {
		t.Fatalf("H: %v", err)
	}
	want, err := messaging.ProposalFeeRecipients(3)
	if err != nil {
		t.Fatal(err)
	}
	if len(at.FeeRecipients) != 1 || !messaging.FeeRecipientsEqual(at.FeeRecipients, want) || at.FeeRecipients[0].Addr != bound {
		t.Fatalf("H: want %+v, got %+v", want, at.FeeRecipients)
	}
}

// From the height a split that cannot be derived aborts the proposal.
func TestAttachAVCConsensusFields_RewardSplitFailsClosed(t *testing.T) {
	resetSlotAndPeriodStores(t)
	t.Cleanup(messaging.SetRewardSplitFromHeightForTest(2))
	tip := uint64(1)
	t.Cleanup(messaging.SetFeeRecipientInputsForTest(
		func(uint64) ([]config.CertSigner, error) { return []config.CertSigner{{PeerID: "peerA"}}, nil },
		func(common.Address) (*big.Int, error) { return new(big.Int), nil },
		func() (uint64, error) { return tip, nil },
	))
	messaging.SetRewardAddressSource(nil) // no source wired
	t.Cleanup(func() { messaging.SetRewardAddressSource(nil) })
	messaging.DefaultSlotStore.AdvanceOnCommit(0)
	messaging.DefaultSlotStore.AdvanceOnCommit(1)
	if err := attachAVCConsensusFields(&config.ZKBlock{BlockNumber: 2}); err == nil || !strings.Contains(err.Error(), "reward-address source not configured") {
		t.Fatalf("an underivable split must abort the proposal, got %v", err)
	}

	// Parent not committed on this node (tip 0 while proposing block 2): the
	// proposal is refused rather than built with an empty split.
	messaging.SetRewardAddressSource(func() (map[string]string, error) {
		return map[string]string{"peerA": "0x1111111111111111111111111111111111111111"}, nil
	})
	tip = 0
	b := &config.ZKBlock{BlockNumber: 2}
	if err := attachAVCConsensusFields(b); err == nil || !strings.Contains(err.Error(), "refusing to propose until block 1 is committed") {
		t.Fatalf("a missing parent must refuse the proposal, got %v", err)
	}
	if len(b.FeeRecipients) != 0 {
		t.Fatalf("a refused proposal must not carry a split, got %+v", b.FeeRecipients)
	}
}
