package Structs

import (
	"context"
	"strings"
	"testing"

	"gossipnode/AVC/BuddyNodes/DataLayer"
	"gossipnode/AVC/BuddyNodes/MessagePassing/BLS_Signer"
	"gossipnode/config"
	"gossipnode/config/PubSubMessages"

	avcvotes "github.com/JupiterMetaLabs/avc/crdt/votes"
	avctypes "github.com/JupiterMetaLabs/avc/types"
	"github.com/ethereum/go-ethereum/common"
	"github.com/libp2p/go-libp2p/core/peer"
)

// W2 rule: accept at YES >= ceil(2N/3) of the whole pool, reject at NO >=
// ceil(2N/3), otherwise no decision; N is the pool, not the votes received.
func TestDecidePool(t *testing.T) {
	votes := func(yes, no int) map[string]int8 {
		m := map[string]int8{}
		for i := 0; i < yes; i++ {
			m[string(rune('a'))+string(rune(i))] = 1
		}
		for i := 0; i < no; i++ {
			m[string(rune('z'))+string(rune(i))] = -1
		}
		return m
	}
	for _, c := range []struct {
		name     string
		yes, no  int
		n        int
		decision int8
		need     int
	}{
		{"66 of 100: no decision", 66, 0, 100, poolNoAnswer, 67},
		{"67 of 100: accept", 67, 0, 100, poolAccept, 67},
		{"67 NO of 100: reject", 10, 67, 100, poolReject, 67},
		{"50/50: no decision", 50, 50, 100, poolNoAnswer, 67},
		{"9 of 15: no decision", 9, 0, 15, poolNoAnswer, 10},
		{"10 of 15: accept", 10, 0, 15, poolAccept, 10},
		{"few votes, all YES: no decision (pool, not votes received)", 3, 0, 15, poolNoAnswer, 10},
		{"empty pool: no decision", 0, 0, 0, poolNoAnswer, 0},
	} {
		d, _, _, need := decidePool(votes(c.yes, c.no), c.n)
		if d != c.decision || need != c.need {
			t.Errorf("%s: decision %d need %d, want %d and %d", c.name, d, need, c.decision, c.need)
		}
	}
}

func TestVoteRulesV2Active(t *testing.T) {
	prev := voteRulesV2FromHeight
	t.Cleanup(func() { voteRulesV2FromHeight = prev })
	voteRulesV2FromHeight = func() uint64 { return 0 }
	if voteRulesV2Active(100) {
		t.Fatal("0 must mean off")
	}
	voteRulesV2FromHeight = func() uint64 { return 50 }
	if voteRulesV2Active(49) || !voteRulesV2Active(50) {
		t.Fatal("active exactly from the activation height")
	}
}

// Cross-block double votes: YES for two different blocks at the same
// (height, period) excludes the validator from every count; YES for blocks
// at different periods both count.
func TestVoteRulesV2_CrossBlockDoubleVote(t *testing.T) {
	t.Setenv("JMDN_BLS_AUTOGEN", "1")
	const height = 8800
	prevFrom, prevAuth := voteRulesV2FromHeight, authorizedCommitteeFn
	t.Cleanup(func() { voteRulesV2FromHeight, authorizedCommitteeFn = prevFrom, prevAuth })
	voteRulesV2FromHeight = func() uint64 { return height }

	blockA := common.HexToHash("0xaaaa").String()  // period 0, the block under decision
	blockB := common.HexToHash("0xbbbb").String()  // period 0, a conflicting block
	blockB1 := common.HexToHash("0xbb01").String() // period 1, a later round
	chA, chB, chB1 := common.HexToHash("0xca").String(), common.HexToHash("0xcb").String(), common.HexToHash("0xc1").String()
	for _, b := range []struct {
		hash, ch string
		period   uint64
	}{{blockA, chA, 0}, {blockB, chB, 0}, {blockB1, chB1, 1}} {
		(&PubSubMessages.ConsensusMessage{ZKBlock: &config.ZKBlock{
			BlockNumber: height, Period: b.period,
			BlockHash: common.HexToHash(b.hash), ConsensusHash: common.HexToHash(b.ch),
		}}).SetGloalVarCacheConsensusMessage()
	}

	engine := avctypes.Controller{CRDTLayer: DataLayer.NewVoteCRDTLayer(nil).CRDTLayer}
	chain := BLS_Signer.DomainChainID()
	var pub string
	vote := func(p peer.ID, hash, ch string) {
		t.Helper()
		resp, ok, err := BLS_Signer.SignMessageForBlock(1, chain, height, hash, ch)
		if err != nil || !ok {
			t.Fatalf("sign: %v", err)
		}
		pub = resp.PubKey
		if err := avcvotes.AddVote(&engine, p, avcvotes.VoteRecord{PeerID: p.String(), Vote: 1, BlockHash: hash, Height: height, BLSSignature: resp.Signature, BLSPubKeyHex: resp.PubKey}); err != nil {
			t.Fatal(err)
		}
	}
	double := stage5TestPeer(t) // YES for A and B at period 0
	honest := stage5TestPeer(t) // YES for A only
	later := stage5TestPeer(t)  // YES for A (p0) and B1 (p1): legitimate
	idle := stage5TestPeer(t)   // in the pool, did not vote
	vote(double, blockA, chA)
	vote(double, blockB, chB)
	vote(honest, blockA, chA)
	vote(later, blockA, chA)
	vote(later, blockB1, chB1)
	SetAuthorizedCommitteeFn(func() (map[string]string, error) {
		return map[string]string{double.String(): pub, honest.String(): pub, later.String(): pub, idle.String(): pub}, nil
	})
	listener := &PubSubMessages.BuddyNode{VoteCRDTLayer: &engine}

	tally, _, _, err := verifiedBlockTally(context.Background(), listener, blockA, height, true)
	if err != nil {
		t.Fatal(err)
	}
	single := tally.SingleVotePeers()
	doubles := crossBlockDoubleVoters(listener, height, 0, blockA, single, tally.Signatures)
	if len(doubles) != 1 || doubles[0].peer != double.String() || doubles[0].blockB != blockB {
		t.Fatalf("double voters %+v, want only the same-period double vote", doubles)
	}
	if doubles[0].recA.BLSSignature == "" || doubles[0].recB.BLSSignature == "" {
		t.Fatal("both signed votes must be kept as proof")
	}

	// Pool of 4, need 3: with the double voter A has 3 YES (accept); without
	// it 2 (no decision). The rule must exclude it, so the result is -1.
	result, _, _, _, err := ProcessVotesFromCRDT(context.Background(), listener, blockA, height)
	if err != nil {
		t.Fatal(err)
	}
	if result != -1 {
		t.Fatalf("result %d: the double voter must not count toward 2/3", result)
	}

	// Below the activation height nothing changes: today's majority rule
	// counts all three YES votes.
	voteRulesV2FromHeight = func() uint64 { return height + 1 }
	if result, _, _, _, err := ProcessVotesFromCRDT(context.Background(), listener, blockA, height); err != nil || result != 1 {
		t.Fatalf("below L1: result %d err %v, want today's majority accept", result, err)
	}
}

func TestValidateVoteRulesV2Config(t *testing.T) {
	prevFrom, prevSet := voteRulesV2FromHeight, ValidatorVoterSetEnabled
	t.Cleanup(func() { voteRulesV2FromHeight, ValidatorVoterSetEnabled = prevFrom, prevSet })

	voteRulesV2FromHeight = func() uint64 { return 0 }
	ValidatorVoterSetEnabled = false
	if err := ValidateVoteRulesV2Config(); err != nil {
		t.Fatalf("rules off: any voter set is fine: %v", err)
	}
	voteRulesV2FromHeight = func() uint64 { return 1000 }
	if ValidateVoteRulesV2Config() == nil {
		t.Fatal("rules on with the committee-only voter set must refuse to start")
	}
	ValidatorVoterSetEnabled = true
	if err := ValidateVoteRulesV2Config(); err != nil {
		t.Fatalf("rules on with the pool voter set: %v", err)
	}
}

func TestLookupConsensusMessageAnySpelling(t *testing.T) {
	hash := "0xabcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789"
	cm := &PubSubMessages.ConsensusMessage{ZKBlock: &config.ZKBlock{BlockNumber: 7, BlockHash: common.HexToHash(hash)}}
	cm.SetGloalVarCacheConsensusMessage()
	t.Cleanup(func() { cm.RemoveGloalVarCacheConsensusMessage() })
	for _, spelling := range []string{hash, strings.ToUpper(hash[2:]), hash[2:], "0x" + strings.ToUpper(hash[2:])} {
		if cm := lookupConsensusMessageAnySpelling(spelling); cm == nil || cm.ZKBlock.BlockNumber != 7 {
			t.Errorf("%q: the cached proposal must be found", spelling)
		}
	}
	if lookupConsensusMessageAnySpelling("0xdead") != nil {
		t.Error("an unknown hash must not be found")
	}
}
