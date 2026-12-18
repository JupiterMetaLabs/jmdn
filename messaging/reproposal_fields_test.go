package messaging

import (
	"strings"
	"testing"

	"gossipnode/Security"
	"gossipnode/config"
	"gossipnode/internal/locking"

	"github.com/ethereum/go-ethereum/common"
)

// Handover §9 Q1 (W2 item 7): a re-proposal of a locked block may change only
// its period; any other consensus field change is refused.
func TestCheckReproposalFields(t *testing.T) {
	// Locked heights are always header-bound (ValidateLockingConfig), which is
	// what puts the fee split and header fields into the consensus hash.
	Security.SetHeaderBinding(Security.HeaderBindingConfig{FromHeight: 1})
	t.Cleanup(func() { Security.SetHeaderBinding(Security.HeaderBindingConfig{}) })
	orig := &config.ZKBlock{
		BlockNumber:   40,
		BlockHash:     common.HexToHash("0x4040"),
		Slot:          40,
		Period:        0,
		FeeRecipients: []config.FeeRecipient{{Addr: common.HexToAddress("0x01"), Weight: 5}},
		VdfProof:      []byte{1, 2, 3},
	}
	orig.ConsensusHash = Security.RecomputeBlockHashWithConsensusFields(orig)
	high := &locking.PQC{Height: 40, Period: 0, BlockHash: orig.BlockHash.Hex(), ConsensusHash: orig.ConsensusHashHex()}

	re := *orig
	re.Period = 3
	re.ConsensusHash = Security.RecomputeBlockHashWithConsensusFields(&re)
	if err := CheckReproposalFields(&re, high); err != nil {
		t.Fatalf("only the period changed: %v", err)
	}

	for name, mutate := range map[string]func(b *config.ZKBlock){
		"fee recipients": func(b *config.ZKBlock) { b.FeeRecipients = nil },
		"VDF proof":      func(b *config.ZKBlock) { b.VdfProof = []byte{9} },
		"reveals":        func(b *config.ZKBlock) { b.RandaoReveals = []config.Reveal{{}} },
	} {
		bad := re
		mutate(&bad)
		bad.ConsensusHash = Security.RecomputeBlockHashWithConsensusFields(&bad)
		if err := CheckReproposalFields(&bad, high); err == nil || !strings.Contains(err.Error(), "other than the period") {
			t.Errorf("%s changed: err %v, want a refusal", name, err)
		}
	}

	other := re
	other.BlockHash = common.HexToHash("0x9999")
	if err := CheckReproposalFields(&other, high); err == nil {
		t.Fatal("a different block must be refused")
	}
}
